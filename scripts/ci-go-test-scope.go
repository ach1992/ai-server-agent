//go:build ignore

// Select real hosted acceptance whose test declarations or shared fixtures
// changed. Use Go's AST (no module resolution, compilation of product code,
// or platform-specific type checking). Identifier/method matches are
// conservative; include package initializers and subprocess test-name strings.
package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// These are hosted proof entrypoints, not all optional/manual acceptance
// tests. The inventory checks named Go selectors and the directly launched
// installed test binary against their actual consumers.
type suite struct {
	dir, gates, names string
}

var suites = []suite{
	{"internal/browser", "browser_flow_changed", "TestBrowserFlowPinnedRuntimeAcceptance TestBrowserFlowReviewAcceptance TestBrowserFlowRefLifecyclePinnedRuntime TestBrowserFlowSnapshotIssuanceRacePinnedRuntime TestBrowserFlowAccessibilityPrivacyPinnedRuntime TestManagedBrowserSessionRunnerPinnedRuntime TestManagedBrowserSessionCrashCleanupPinnedRuntime TestManagedBrowserSessionCapturePinnedRuntime TestManagedBrowserLargeImageContinuationPinnedChromium TestManagedBrowserNormalCloseDefersExecutorTraceCleanup TestIsolatedManagedBrowserRealProfileSeparation TestIsolatedBrowserProfileReclaimedAfterSIGKILLPinnedRuntime TestManagedCredentialLoginPinnedChromium TestIsolatedChromiumSandboxPinnedWorkerCompatibility"},
	{"internal/executor", "browser_flow_changed", "TestBrowserSessionLeaseAndPrincipalBinding TestMappedBrowserSessionHostUIDAcrossPeers"},
	{"internal/executor", "terminal_changed", "TestWorkerTmuxLongPasteByteIntegrity"},
	{"internal/executor", "transfer_changed", "TestWorkspaceTransferActualWorkerHelperLandlock"},
	{"internal/executor", "sql_changed", "TestSQLMaterializedViewWorkerCrossFileHistory TestSQLPostgresOrdinaryMovesRealWorkerDefinition TestSQLSelectAliasWorkerCrossFileNavigation TestSQLDirectDMLWorkerCrossFileNavigation TestSQLColumnWorkerCrossFileVersionAndLifecycle TestSQLConstraintWorkerCrossFileQualifiedVersions TestSQLSourceNavigationWorkerCrossFileVersionsAndHistory"},
	{"internal/mcp", "sql_changed", "TestDirectMCPSQLSelectAliasClientAcceptance"},
	{"internal/executor", "lsp_changed", "TestCodeGoRealWorkerReadAndGopls"},
	{"internal/mcp", "lsp_changed", "TestDirectMCPGoSemanticClientAcceptance"},
	{"internal/executor", "shell_dap_changed installed_lifecycle_changed", "TestShellDAPRootOwnedIPCRejectsSameUIDPeerAndPreservesActivation TestShellDAPInstalledPrivateCgroupLifecycleCI"},
	{"internal/executor", "root_execution_changed", "TestRootCommandIgnoresWorkerStartupFiles TestStructuredProgramArgvJSONAndStderr TestStructuredProgramBinaryAndValidation TestStructuredProgramSignal TestStructuredProgramObservedExitOnCleanupFailure TestStructuredRootProgramIdentity TestStructuredRootProgramCredentialRedaction TestLocalMCPWorkerIdentity TestWorkerCargoPathThroughExecutor"},
	{"internal/executor", "root_workspace_changed", "TestWorkerWorkspaceRootDelegation"},
	{"internal/executor", "root_probe_changed", "TestEnvironmentToolVersionGoRootDelegatesTelemetryFreeProbe"},
	// Installed acceptance launches the compiled test executable with
	// local-mcp-fixture, not -run. TestMain and its reachable test helpers
	// are inputs to this independent proof as well as ordinary Go tests.
	{"internal/executor", "installed_runtime_changed", "TestMain"},
}

type declaration struct {
	file string
	node ast.Decl
}

type index struct {
	names   map[string][]*declaration
	globals []*declaration
}

func git(args ...string) ([]byte, error) {
	return exec.Command("git", args...).Output()
}

func sources(ref, dir string) (map[string][]byte, error) {
	out := map[string][]byte{}
	if ref == "WORKTREE" {
		files, err := os.ReadDir(dir)
		if err != nil {
			if os.IsNotExist(err) {
				return out, nil
			}
			return nil, err
		}
		for _, f := range files {
			if !strings.HasSuffix(f.Name(), "_test.go") {
				continue
			}
			if !f.Type().IsRegular() {
				return nil, fmt.Errorf("nonregular test input: %s", f.Name())
			}
			p := path.Join(dir, f.Name())
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			out[p] = data
		}
		return out, nil
	}
	// Resolve exact tree entries first, then read all requested blobs through
	// one native Git batch process. No path interpolation, per-file Git
	// startup, checkout, or product build. Validate framing and identity
	// before accepting any dependency proof.
	list, err := git("ls-tree", "-r", "-z", ref, "--", dir)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return out, nil
	}
	if list[len(list)-1] != 0 {
		return nil, fmt.Errorf("incomplete tree framing in %s", ref)
	}
	type entry struct{ path, oid string }
	var entries []entry
	var input strings.Builder
	for _, line := range strings.Split(string(list[:len(list)-1]), "\x00") {
		if line == "" {
			return nil, fmt.Errorf("empty tree entry in %s", ref)
		}
		meta, p, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, fmt.Errorf("invalid tree entry in %s", ref)
		}
		if path.Dir(p) != dir || !strings.HasSuffix(p, "_test.go") {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) != 3 || (fields[0] != "100644" && fields[0] != "100755") || fields[1] != "blob" {
			return nil, fmt.Errorf("nonregular test input: %s", p)
		}
		oid := fields[2]
		entries = append(entries, entry{p, oid})
		input.WriteString(oid + "\n")
	}
	if len(entries) == 0 {
		return out, nil
	}
	cmd := exec.Command("git", "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(input.String())
	data, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(bytes.NewReader(data))
	for _, e := range entries {
		header, err := reader.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("missing blob header for %s: %w", e.path, err)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != e.oid || fields[1] != "blob" {
			return nil, fmt.Errorf("unexpected blob identity for %s", e.path)
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size >= len(data) {
			return nil, fmt.Errorf("invalid blob length for %s", e.path)
		}
		src := make([]byte, size)
		if _, err := io.ReadFull(reader, src); err != nil {
			return nil, fmt.Errorf("incomplete blob for %s: %w", e.path, err)
		}
		if separator, err := reader.ReadByte(); err != nil || separator != '\n' {
			return nil, fmt.Errorf("invalid blob separator for %s", e.path)
		}
		out[e.path] = src
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing blob data")
	}
	return out, nil
}

func receiverName(expr ast.Expr) string {
	switch v := expr.(type) {
	case *ast.Ident:
		return v.Name
	case *ast.StarExpr:
		return receiverName(v.X)
	case *ast.IndexExpr:
		return receiverName(v.X)
	case *ast.IndexListExpr:
		return receiverName(v.X)
	case *ast.ParenExpr:
		return receiverName(v.X)
	}
	return ""
}

func buildIndex(files map[string][]byte) (index, error) {
	idx := index{names: map[string][]*declaration{}}
	for p, data := range files {
		f, err := parser.ParseFile(token.NewFileSet(), p, data, parser.SkipObjectResolution|parser.ParseComments)
		if err != nil {
			return idx, err
		}
		// Nonstandard linkage/embedding directives can create dependencies
		// outside this source graph. Do not assert a narrow fixture plan.
		for _, group := range f.Comments {
			for _, comment := range group.List {
				if strings.HasPrefix(comment.Text, "//go:") && !strings.HasPrefix(comment.Text, "//go:build ") {
					return idx, fmt.Errorf("unresolved compiler directive in %s", p)
				}
			}
		}
		for _, d := range f.Decls {
			n := &declaration{p, d}
			add := func(name string) {
				idx.names[name] = append(idx.names[name], n)
			}
			switch d := d.(type) {
			case *ast.FuncDecl:
				add(d.Name.Name)
				if d.Recv != nil {
					if len(d.Recv.List) != 1 {
						return idx, fmt.Errorf("unresolved receiver in %s", p)
					}
					receiver := receiverName(d.Recv.List[0].Type)
					if receiver == "" {
						return idx, fmt.Errorf("unresolved receiver in %s", p)
					}
					// A test-defined type may implement an interface whose
					// methods are invoked by product code, not a test.
					add(receiver)
				}
				if d.Recv == nil && (d.Name.Name == "init" || d.Name.Name == "TestMain") {
					idx.globals = append(idx.globals, n)
				}
			case *ast.GenDecl:
				// Package variable initializers execute even with -run.
				if d.Tok == token.VAR {
					idx.globals = append(idx.globals, n)
				}
				for _, spec := range d.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						add(spec.Name.Name)
					case *ast.ValueSpec:
						for _, id := range spec.Names {
							add(id.Name)
						}
					}
				}
			}
		}
	}
	return idx, nil
}

var testName = regexp.MustCompile("\\bTest[A-Z][A-Za-z0-9_]*\\b")

func (idx index) reaches(names string, changed map[string]bool) (bool, error) {
	stack := append([]*declaration(nil), idx.globals...)
	for _, name := range strings.Fields(names) {
		roots := idx.names[name]
		if len(roots) == 0 {
			return false, fmt.Errorf("hosted test %s absent", name)
		}
		stack = append(stack, roots...)
	}
	seen := map[*declaration]bool{}
	for len(stack) != 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[n] {
			continue
		}
		seen[n] = true
		if changed[n.file] {
			return true, nil
		}
		ast.Inspect(n.node, func(node ast.Node) bool {
			switch v := node.(type) {
			case *ast.Ident:
				stack = append(stack, idx.names[v.Name]...)
			case *ast.BasicLit:
				if v.Kind == token.STRING {
					for _, name := range testName.FindAllString(v.Value, -1) {
						stack = append(stack, idx.names[name]...)
					}
				}
			}
			return true
		})
	}
	return false, nil
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--inventory" {
		for _, s := range suites {
			for _, n := range strings.Fields(s.names) {
				fmt.Println(s.dir, n, s.gates)
			}
		}
		return
	}
	if len(os.Args) < 4 {
		os.Exit(2)
	}
	changed := map[string]map[string]bool{}
	for _, p := range os.Args[3:] {
		dir := path.Dir(p)
		if changed[dir] == nil {
			changed[dir] = map[string]bool{}
		}
		changed[dir][p] = true
	}
	flags := map[string]bool{}
	for dir, files := range changed {
		var relevant []suite
		for _, s := range suites {
			if s.dir == dir {
				relevant = append(relevant, s)
			}
		}
		if len(relevant) == 0 {
			continue
		}
		// Compare both sides: a removed/moved declaration can invalidate
		// an old proof even if the new tree has no remaining reference.
		found := map[string]bool{}
		for _, ref := range []string{os.Args[1], os.Args[2]} {
			if ref == "-" {
				continue
			}
			input, err := sources(ref, dir)
			for p := range input {
				if files[p] {
					found[p] = true
				}
			}
			var idx index
			if err == nil {
				idx, err = buildIndex(input)
			}
			// Incomplete sources, parse failures or unknown proof identities
			// retain every hosted proof for this package, not the whole repo.
			for _, s := range relevant {
				selected := true
				if err == nil {
					match, proofErr := idx.reaches(s.names, files)
					selected = proofErr != nil || match
				}
				if selected {
					for _, g := range strings.Fields(s.gates) {
						flags[g] = true
					}
				}
			}
		}
		// A path-only query without either source image is not proof that
		// the fixture is independent (e.g. deleted, renamed or missing file).
		if len(found) != len(files) {
			for _, s := range relevant {
				for _, g := range strings.Fields(s.gates) {
					flags[g] = true
				}
			}
		}
	}
	var result []string
	for flag := range flags {
		result = append(result, flag)
	}
	sort.Strings(result)
	for _, flag := range result {
		fmt.Println(flag + "=true")
	}
}
