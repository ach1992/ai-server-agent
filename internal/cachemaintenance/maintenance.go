package cachemaintenance

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Maintenance is intentionally an operator/worker CLI, not another daemon or
// MCP execution stack. It only retires known regenerable data; ordinary Go,
// Cargo and other tool invocations remain unchanged.
type maintenanceOptions struct {
	workspace, scratchID                                string
	apply                                               bool
	maxUsed, minFree, goBudget, olderDays, goOlderHours int
}

type cleanupItem struct {
	Kind         string `json:"kind"`
	Path         string `json:"path"`
	Bytes        int64  `json:"allocated_bytes"`
	Planned      int64  `json:"planned_bytes"`
	Removed      int64  `json:"removed_bytes"`
	Status       string `json:"status"`
	Reason       string `json:"reason,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
	SizeMeasured *bool  `json:"size_measured,omitempty"`
}

type maintenanceReport struct {
	Operation       string        `json:"operation"`
	Apply           bool          `json:"apply"`
	ScratchID       string        `json:"scratch_id,omitempty"`
	Time            string        `json:"timestamp"`
	WorkspaceBefore disk          `json:"workspace_before"`
	WorkspaceAfter  disk          `json:"workspace_after"`
	HomeBefore      disk          `json:"home_before"`
	HomeAfter       disk          `json:"home_after"`
	Managed         *report       `json:"managed_go_cache,omitempty"`
	Items           []cleanupItem `json:"items"`
	Error           string        `json:"error,omitempty"`
}

func maintenanceFlags(args []string, stderr io.Writer) (maintenanceOptions, error) {
	var o maintenanceOptions
	f := flag.NewFlagSet("cache maintenance", flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.workspace, "workspace", "", "configured absolute worker workspace")
	f.BoolVar(&o.apply, "apply", false, "apply eligible cleanup (default is preview)")
	f.StringVar(&o.scratchID, "scratch-id", "", "restrict preview/apply to this exact managed scratch ID (never other caches)")
	f.IntVar(&o.maxUsed, "max-used-percent", 80, "filesystem pressure percentage")
	f.IntVar(&o.minFree, "min-free-mib", 4096, "desired available MiB")
	f.IntVar(&o.goBudget, "go-cache-mib", 5120, "shared Go cache cleanup trigger in MiB (0: pressure only)")
	f.IntVar(&o.olderDays, "older-days", 7, "minimum idle days for Rust/download caches")
	f.IntVar(&o.goOlderHours, "go-older-hours", 48, "minimum shared Go cache age in hours, plus native one-hour mtime grace")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	// An explicitly empty selector must never fall back to global apply.
	var selected bool
	f.Visit(func(fl *flag.Flag) {
		if fl.Name == "scratch-id" {
			selected = true
		}
	})
	if selected && !validScratchID(o.scratchID) {
		return o, errors.New("invalid scratch ID; use scratch list")
	}
	if f.NArg() != 0 || o.maxUsed < 1 || o.maxUsed > 100 || o.minFree < 0 || o.minFree > 1<<30 || o.goBudget < 0 || o.goBudget > 1<<30 ||
		o.olderDays < 1 || o.olderDays > 36500 || o.goOlderHours < 1 || o.goOlderHours > 876000 {
		return o, errors.New("invalid maintenance policy")
	}
	return o, nil
}

func runMaintenance(args []string, stdout, stderr io.Writer) int {
	// Timer capability probe: an older compatible rollback skips the unit.
	if len(args) == 1 && args[0] == "--supported" {
		return 0
	}
	check := len(args) > 0 && args[0] == "--check-policy"
	if check {
		args = args[1:]
	}
	helpOut := stderr
	if helpFlag(args) {
		helpOut = stdout
	}
	o, err := maintenanceFlags(args, helpOut)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if check {
		return 0
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(stderr, "maintenance must run as the worker, not root")
		return 1
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if !filepath.IsAbs(o.workspace) || !filepath.IsAbs(home) {
		fmt.Fprintln(stderr, "absolute workspace and worker HOME required")
		return 2
	}
	r, err := maintain(time.Now(), home, o, workerBusy)
	if err != nil {
		r.Error = err.Error()
	}
	if e := json.NewEncoder(stdout).Encode(r); e != nil {
		fmt.Fprintln(stderr, e)
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "maintenance:", err)
		return 1
	}
	return 0
}

func (o maintenanceOptions) pressured(d disk) bool {
	return pressure(d, o.maxUsed, uint64(o.minFree)*1024*1024)
}

func owned(info fs.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Geteuid())
}
func allocated(info fs.FileInfo) int64 {
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return s.Blocks * 512
	}
	return info.Size()
}

func beneath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

// Only clean real worker-owned directories. No symlink redirection, including
// parent components. Custom external paths remain usable but are not adopted.
func realDir(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if resolved != filepath.Clean(path) {
		return errors.New("symlinked path")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || !owned(info) {
		return errors.New("not a worker-owned directory")
	}
	return nil
}

// A bind mount can share st_dev, so check native mount paths as well as
// ownership. Do not recursively retire a tree that contains another mount.
func mountPoints() ([]string, error) {
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	var paths []string
	unescape := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, "\\")
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 6 {
			return nil, errors.New("unrecognized mount inventory")
		}
		paths = append(paths, unescape.Replace(f[4]))
	}
	if len(paths) == 0 {
		return nil, errors.New("empty mount inventory")
	}
	return paths, nil
}
func mountAt(path string, mounts []string) bool {
	for _, m := range mounts {
		if path == m {
			return true
		}
	}
	return false
}

// A configured storage root may itself be mounted. A different mount
// strictly inside that root must not be crossed by direct candidate discovery.
func nestedMount(base, path string, mounts []string) string {
	base = filepath.Clean(base)
	for _, m := range mounts {
		if m != base && beneath(base, m) && beneath(m, path) {
			return m
		}
	}
	return ""
}

func containsMount(path string, mounts []string) bool {
	for _, m := range mounts {
		if beneath(path, m) {
			return true
		}
	}
	return false
}

// Inspect only the current worker's processes. Arguments are used solely to
// recognize tool launchers (e.g. python -m pip); never include them in reports.
func visitWorkerProcesses(visit func(string, string) (bool, error)) (bool, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		dir := filepath.Join("/proc", entry.Name())
		info, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if !owned(info) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, "comm"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		found, err := visit(dir, strings.TrimSpace(string(b)))
		if found || err != nil {
			return found, err
		}
	}
	return false, nil
}

func matchesToolProcess(comm string, names []string) bool {
	for _, name := range names {
		// Native launchers may use a suffix (npm-cli) or set a process
		// title (npm install). Linux comm truncation preserves these prefixes.
		if comm == name || strings.HasPrefix(comm, name+"-") ||
			strings.HasPrefix(comm, name+" ") ||
			(name == "go" && strings.HasPrefix(comm, "go1.")) {
			return true
		}
	}
	return false
}

func workerBusy(names ...string) (bool, error) {
	return visitWorkerProcesses(func(dir, comm string) (bool, error) {
		if matchesToolProcess(comm, names) {
			return true, nil
		}
		if !(strings.HasPrefix(comm, "python") || strings.HasPrefix(comm, "php") || comm == "node") {
			return false, nil
		}
		b, err := os.ReadFile(filepath.Join(dir, "cmdline"))
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		for _, arg := range strings.Split(string(b), "\x00") {
			base := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(arg), ".js"), ".phar")
			if matchesToolProcess(base, names) {
				return true, nil
			}
		}
		return false, nil
	})
}

// Cargo's build lock protects a build, not a separately started binary
// from the target tree. Retain that tree while an observed worker uses it.
func workerUsesTree(path string) (bool, error) {
	return visitWorkerProcesses(func(dir, _ string) (bool, error) {
		for _, name := range []string{"exe", "cwd"} {
			link, err := os.Readlink(filepath.Join(dir, name))
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				continue
			}
			if err != nil {
				return false, err
			}
			if filepath.IsAbs(link) && beneath(path, strings.TrimSuffix(link, " (deleted)")) {
				return true, nil
			}
		}
		return false, nil
	})
}

// Serialize maintenance applies, without locking ordinary project commands.
func maintenanceLease(home string) (*os.File, error) {
	if err := realDir(home); err != nil {
		return nil, err
	}
	// The lease belongs to the configured worker HOME, not a cache path
	// that may have a protected mounted ancestor. Do not create directories
	// or a lock inside such a mount merely to maintain other caches.
	path := filepath.Join(home, ".ai-server-agent-maintenance.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !owned(info) || info.Mode().Perm()&0077 != 0 {
		f.Close()
		return nil, errors.New("invalid maintenance lease")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("maintenance lease: %w", err)
	}
	return f, nil
}

type busyCheck func(...string) (bool, error)

var goProcesses = []string{"go", "compile", "link", "cgo", "asm", "vet", "gopls"}
var rustProcesses = []string{"cargo", "rustc", "rustdoc", "rust-analyzer"}

// Read-only preview and apply use identical candidate selection. Each action
// rechecks its own filesystem and current metadata. Active processes are an
// additional conservative deferral, not a global lock on arbitrary shell work.
func maintain(now time.Time, home string, o maintenanceOptions, busy busyCheck) (r maintenanceReport, resultErr error) {
	r = maintenanceReport{Operation: "maintenance", Apply: o.apply, ScratchID: o.scratchID, Time: now.UTC().Format(time.RFC3339), Items: []cleanupItem{}}
	for _, p := range []string{home, o.workspace} {
		if err := realDir(p); err != nil {
			return r, fmt.Errorf("inspect %q: %w", p, err)
		}
	}
	if o.apply {
		lease, err := maintenanceLease(home)
		if err != nil {
			return r, err
		}
		defer release(lease)
	}
	addItem := func(item cleanupItem, err error) {
		if err != nil {
			item.Status = "partial-error"
			item.Reason = err.Error()
			resultErr = errors.Join(resultErr, err)
		}
		r.Items = append(r.Items, item)
	}
	var err error
	r.WorkspaceBefore, err = diskAt(o.workspace)
	if err != nil {
		return r, err
	}
	r.HomeBefore, err = diskAt(home)
	if err != nil {
		return r, err
	}
	defer func() {
		var e error
		r.WorkspaceAfter, e = diskAt(o.workspace)
		resultErr = errors.Join(resultErr, e)
		r.HomeAfter, e = diskAt(home)
		resultErr = errors.Join(resultErr, e)
	}()
	mounts, err := mountPoints()
	if err != nil {
		return r, err
	}

	// An exact target uses the same maintenance lease, policy, diagnostics
	// and retirement implementation, but never visits other cache owners.
	if o.scratchID != "" {
		maintainScratch(now, mounts, o, addItem)
		return r, resultErr
	}

	// Reuse the existing leased, marked disposable Go task-cache mechanism.
	// An abandoned task cache has no reuse value; the existing one-hour grace
	// and active lease remain mandatory even when storage is not pressured.
	scratchArea := filepath.Join(o.workspace, scratchRootName)
	// A custom cache location inside the reserved scratch area must not bypass
	// its explicit release/preservation contract during automated maintenance.
	if path, e := managedPath(); e == nil && beneath(scratchArea, path) {
		addItem(cleanupItem{Kind: "go-task-cache", Path: path, Status: "skipped", Reason: "managed scratch lifecycle owns this path"}, nil)
	} else {
		managed, err := pruneWithMounts(now, o.apply, true, time.Hour, o.maxUsed, uint64(o.minFree)*1024*1024, mounts)
		if err != nil {
			managed.Error = err.Error()
			resultErr = errors.Join(resultErr, err)
		}
		r.Managed = &managed
	}

	maintainScratch(now, mounts, o, addItem)

	if _, err := exec.LookPath("go"); err == nil {
		_, shared, err := paths()
		if err != nil {
			r.Items = append(r.Items, cleanupItem{Kind: "go-build", Status: "skipped", Reason: err.Error()})
		} else if beneath(scratchArea, shared) {
			addItem(cleanupItem{Kind: "go-build", Path: shared, Status: "skipped", Reason: "managed scratch lifecycle owns this path"}, nil)
		} else {
			item, e := cleanSharedGo(now, shared, home, mounts, o, busy)
			addItem(item, e)
		}
	} else {
		r.Items = append(r.Items, cleanupItem{Kind: "go-build", Status: "skipped", Reason: "Go is not installed"})
	}

	// Discover conventional Cargo targets, including nested projects/worktrees.
	// Avoid descending into VCS and generated/dependency trees.
	err = filepath.WalkDir(o.workspace, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			r.Items = append(r.Items, cleanupItem{Kind: "workspace-scan", Path: path, Status: "skipped", Reason: walkErr.Error()})
			if d == nil || d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path == o.workspace {
			return nil
		}
		// This namespace has one owner; do not discover independent cache
		// candidates within active, pinned, or otherwise retained scratch.
		if path == scratchArea {
			return fs.SkipDir
		}
		// First-use store stages are private metadata-only allocations.
		// Report but never adopt or scan them as independent cache trees.
		if filepath.Dir(path) == filepath.Clean(o.workspace) && scratchRootStage(d.Name()) {
			addItem(cleanupItem{Kind: "managed-scratch", Path: path, Status: "skipped", Reason: "unpublished scratch store initialization; inspect manually if interrupted"}, nil)
			return fs.SkipDir
		}
		// Check mounts before recognizing a Cargo target.
		if mountAt(path, mounts) {
			return fs.SkipDir
		}
		switch d.Name() {
		case ".git", "node_modules", "vendor", ".cache", ".npm", ".cargo", ".rustup", ".venv":
			return fs.SkipDir
		case "target":
			if _, e := os.Lstat(filepath.Join(filepath.Dir(path), "Cargo.toml")); e == nil {
				item, e := cleanRust(now, path, mounts, o, busy)
				addItem(item, e)
			}
			return fs.SkipDir
		}
		return nil
	})
	resultErr = errors.Join(resultErr, err)

	// Only named download/analysis cache subtrees, not package stores,
	// configurations, credentials, workspace files or general HOME contents.
	for _, base := range []string{home, o.workspace} {
		for _, c := range []struct {
			rel       string
			processes []string
		}{
			{".npm/_cacache", []string{"npm", "npx"}},
			{".cache/pip", []string{"pip", "pip3", "uv"}},
			{".cache/composer/files", []string{"composer"}},
			{".cache/composer/repo", []string{"composer"}},
			{".local/share/NuGet/http-cache", []string{"dotnet", "MSBuild"}},
			{".cache/phpactor", []string{"phpactor"}},
			{".cache/staticcheck", []string{"staticcheck"}},
			{".cache/gopls", []string{"gopls"}},
			{".cache/goimports", []string{"goimports"}},
		} {
			path := filepath.Join(base, c.rel)
			if beneath(scratchArea, path) {
				continue
			}
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
				continue
			}
			item, e := cleanStaleTree(now, base, path, c.processes, mounts, o, busy)
			addItem(item, e)
		}
	}
	return r, resultErr
}

type oldEntry struct {
	name  string
	info  fs.FileInfo
	bytes int64
}

// Go itself marks recently used entries through mtime (with up to an hour's
// approximation) and trims old -a/-d entries. Reuse that convention for a
// bounded pressure/size-triggered trim of regular files, not a full reset or
// manipulation of Go's index/trim/fuzz metadata. Unknown layouts are skipped.
func goHex(s string) bool {
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}
func goEntry(bucket, name string) bool {
	return len(bucket) == 2 && goHex(bucket) && len(name) == 66 && strings.HasPrefix(name, bucket) &&
		goHex(name[:64]) && (strings.HasSuffix(name, "-a") || strings.HasSuffix(name, "-d"))
}
func cleanSharedGo(now time.Time, path, home string, mounts []string, o maintenanceOptions, busy busyCheck) (cleanupItem, error) {
	item := cleanupItem{Kind: "go-build", Path: path, Status: "skipped"}
	base := home
	if beneath(o.workspace, path) && (!beneath(home, path) || beneath(home, o.workspace)) {
		base = o.workspace
	}
	if !beneath(base, path) {
		item.Reason = "effective cache outside worker HOME/workspace"
		return item, nil
	}
	if m := nestedMount(base, path, mounts); m != "" {
		item.Reason = "cache crosses mount boundary: " + m
		return item, nil
	}
	if err := realDir(path); err != nil {
		item.Reason = err.Error()
		return item, nil
	}
	if containsMount(path, mounts) {
		item.Reason = "cache contains a mount"
		return item, nil
	}
	b, err := readOwnershipMarker(filepath.Join(path, "README"))
	if err != nil || !strings.HasPrefix(string(b), "This directory holds cached build artifacts from the Go build system.") {
		item.Reason = "unrecognized Go cache layout"
		return item, nil
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return item, err
	}
	defer root.Close()
	cutoff := now.Add(-time.Duration(o.goOlderHours+1) * time.Hour)
	var old []oldEntry
	buckets, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return item, err
	}
	for _, bucket := range buckets {
		if !bucket.IsDir() || len(bucket.Name()) != 2 || !goHex(bucket.Name()) {
			continue
		}
		files, err := fs.ReadDir(root.FS(), bucket.Name())
		if err != nil {
			return item, err
		}
		for _, f := range files {
			if !goEntry(bucket.Name(), f.Name()) {
				continue
			}
			info, err := f.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return item, err
			}
			if !info.Mode().IsRegular() || !owned(info) {
				continue
			}
			size := allocated(info)
			item.Bytes += size
			if info.ModTime().Before(cutoff) {
				old = append(old, oldEntry{filepath.Join(bucket.Name(), f.Name()), info, size})
			}
		}
	}
	d, err := diskAt(path)
	if err != nil {
		return item, err
	}
	var need int64
	if o.goBudget > 0 {
		need = max(0, item.Bytes-int64(o.goBudget)*1024*1024)
	}
	if o.pressured(d) {
		targetFree := max(uint64(o.minFree)*1024*1024, d.TotalBytes/100*uint64(101-o.maxUsed))
		if targetFree > d.AvailableBytes {
			need = max(need, int64(targetFree-d.AvailableBytes))
		}
	}
	if need == 0 {
		item.Status = "retained"
		item.Reason = "below cleanup triggers"
		return item, nil
	}
	active, err := busy(goProcesses...)
	if err != nil {
		return item, err
	}
	if active {
		item.Reason = "Go tooling active"
		return item, nil
	}
	sort.Slice(old, func(i, j int) bool { return old[i].info.ModTime().Before(old[j].info.ModTime()) })
	item.Status = "retained"
	item.Reason = "no sufficiently old recognized entries"
	for i, e := range old {
		if item.Planned >= need {
			break
		}
		if o.apply && i%128 == 0 {
			active, err = busy(goProcesses...)
			if err != nil {
				return item, err
			}
			if active {
				item.Status = "deferred"
				item.Reason = "Go tooling became active"
				return item, nil
			}
		}
		current, err := root.Lstat(e.name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return item, err
		}
		if !current.Mode().IsRegular() || !os.SameFile(e.info, current) || !current.ModTime().Before(cutoff) {
			continue
		}
		item.Planned += e.bytes
		item.Status = "eligible"
		item.Reason = "old regular Go cache entries"
		if o.apply {
			if err := root.Remove(e.name); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				item.Status = "partial-error"
				item.Reason = err.Error()
				return item, err
			}
			item.Removed += e.bytes
			item.Status = "cleaned"
		}
	}
	return item, nil
}

// The native Cargo build-directory flock is held across build operations.
// Keep its inode and all final binaries/other profiles/test evidence intact;
// only conventional generated intermediate subtrees are retired.
func cleanRust(now time.Time, target string, mounts []string, o maintenanceOptions, busy busyCheck) (cleanupItem, error) {
	profile := filepath.Join(target, "debug")
	item := cleanupItem{Kind: "rust-debug", Path: profile, Status: "skipped"}
	if err := realDir(target); err != nil {
		item.Reason = err.Error()
		return item, nil
	}
	if err := realDir(profile); err != nil {
		item.Reason = err.Error()
		return item, nil
	}
	if mountAt(target, mounts) || containsMount(profile, mounts) {
		item.Reason = "Cargo target or profile contains a mount"
		return item, nil
	}
	tag, err := readOwnershipMarker(filepath.Join(target, "CACHEDIR.TAG"))
	if err != nil || !strings.HasPrefix(string(tag), "Signature: 8a477f597d28d172789f06886806bc55") || !strings.Contains(string(tag), "created by cargo") {
		item.Reason = "unrecognized Cargo target"
		return item, nil
	}
	// Respect tracked output and explicit project ignore rules. Do not adopt
	// arbitrary non-Git directories merely because they are named target.
	repo := filepath.Dir(target)
	cmd := exec.Command("git", "-C", repo, "ls-files", "-z", "--", "target/debug")
	tracked, err := cmd.Output()
	if err != nil || len(tracked) > 0 {
		item.Reason = "profile not proven untracked"
		return item, nil
	}
	if err := exec.Command("git", "-C", repo, "check-ignore", "-q", "--", "target/debug/").Run(); err != nil {
		item.Reason = "profile not ignored by Git"
		return item, nil
	}
	root, err := os.OpenRoot(profile)
	if err != nil {
		return item, err
	}
	defer root.Close()
	lock, err := root.OpenFile(".cargo-lock", os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		item.Reason = "native Cargo lock unavailable"
		return item, nil
	}
	defer lock.Close()
	li, err := lock.Stat()
	if err != nil || !li.Mode().IsRegular() || !owned(li) {
		item.Reason = "invalid native Cargo lock"
		return item, nil
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			item.Reason = "Cargo build directory locked"
			return item, nil
		}
		return item, err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	active, err := busy(rustProcesses...)
	if err != nil {
		return item, err
	}
	if active {
		item.Reason = "Rust tooling active"
		return item, nil
	}
	inUse, err := workerUsesTree(profile)
	if err != nil {
		return item, err
	}
	if inUse {
		item.Reason = "worker process uses Cargo target"
		return item, nil
	}
	cutoff := now.Add(-time.Duration(o.olderDays) * 24 * time.Hour)
	// Only intermediates; never remove debug root, lock, examples/binaries,
	// release directories or custom validation directories.
	var names []string
	var recent bool
	for _, name := range []string{"deps", "incremental", "build", ".fingerprint"} {
		info, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return item, err
		}
		if !info.IsDir() || !owned(info) {
			item.Reason = "unexpected Cargo intermediate path"
			return item, nil
		}
		size, newest, err := treeStats(root.FS(), name)
		if err != nil {
			item.Reason = err.Error()
			return item, nil
		}
		item.Bytes += size
		recent = recent || !newest.Before(cutoff)
		names = append(names, name)
	}
	if recent {
		item.Status = "retained"
		item.Reason = "recent Cargo artifacts"
		return item, nil
	}
	if len(names) == 0 {
		item.Status = "retained"
		item.Reason = "no recognized intermediates"
		return item, nil
	}
	item.Planned = item.Bytes
	item.Status = "eligible"
	item.Reason = "stale Cargo intermediates"
	if !o.apply {
		return item, nil
	}
	for _, name := range names {
		// A changed lock pathname is not the lock we acquired.
		current, err := root.Lstat(".cargo-lock")
		if err != nil || !os.SameFile(current, li) {
			item.Status = "deferred"
			item.Reason = "Cargo lock changed"
			return item, nil
		}
		size, newest, err := treeStats(root.FS(), name)
		if err != nil {
			return item, err
		}
		if !newest.Before(cutoff) {
			item.Status = "deferred"
			item.Reason = "Cargo artifacts changed"
			return item, nil
		}
		if err := root.RemoveAll(name); err != nil {
			item.Status = "partial-error"
			item.Reason = err.Error()
			return item, err
		}
		item.Removed += size
		item.Status = "cleaned"
	}
	return item, nil
}

func treeStats(root fs.FS, name string) (size int64, newest time.Time, err error) {
	err = fs.WalkDir(root, name, func(_ string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if !owned(info) || (!info.IsDir() && !info.Mode().IsRegular()) {
			return errors.New("tree contains non-owned or non-regular entry")
		}
		size += allocated(info)
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return
}

func cleanStaleTree(now time.Time, base, path string, processes, mounts []string, o maintenanceOptions, busy busyCheck) (cleanupItem, error) {
	item := cleanupItem{Kind: "tool-cache", Path: path, Status: "skipped"}
	if m := nestedMount(base, path, mounts); m != "" {
		item.Reason = "cache crosses mount boundary: " + m
		return item, nil
	}
	if err := realDir(path); err != nil {
		item.Reason = err.Error()
		return item, nil
	}
	if containsMount(path, mounts) {
		item.Reason = "cache contains a mount"
		return item, nil
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return item, err
	}
	defer root.Close()
	name := filepath.Base(path)
	size, newest, err := treeStats(root.FS(), name)
	if err != nil {
		item.Reason = err.Error()
		return item, nil
	}
	item.Bytes = size
	d, err := diskAt(path)
	if err != nil {
		return item, err
	}
	if !o.pressured(d) || !newest.Before(now.Add(-time.Duration(o.olderDays)*24*time.Hour)) {
		item.Status = "retained"
		item.Reason = "no pressure or recent data"
		return item, nil
	}
	active, err := busy(processes...)
	if err != nil {
		return item, err
	}
	if active {
		item.Reason = "related tooling active"
		return item, nil
	}
	item.Planned = size
	item.Status = "eligible"
	item.Reason = "stale known cache under pressure"
	if !o.apply {
		return item, nil
	}
	// Recheck freshness immediately before retiring the known cache subtree.
	_, last, err := treeStats(root.FS(), name)
	if err != nil {
		return item, err
	}
	if !last.Before(now.Add(-time.Duration(o.olderDays) * 24 * time.Hour)) {
		item.Status = "deferred"
		item.Reason = "cache changed"
		return item, nil
	}
	active, err = busy(processes...)
	if err != nil {
		return item, err
	}
	if active {
		item.Status = "deferred"
		item.Reason = "related tooling became active"
		return item, nil
	}
	if err := root.RemoveAll(name); err != nil {
		item.Status = "partial-error"
		item.Reason = err.Error()
		return item, err
	}
	item.Removed = size
	item.Status = "cleaned"
	return item, nil
}
