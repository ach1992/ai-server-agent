package executor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"
)

// A per-request worker subprocess uses kernel-enforced filesystem rights.
// Its own parent worker shell remains unrestricted; this protects the narrow
// structured workspace file tool, not arbitrary worker commands.
// Linux with Landlock disabled or unsupported is fail-closed for this tool.
const workerLandlockHandled = unix.LANDLOCK_ACCESS_FS_READ_FILE |
	unix.LANDLOCK_ACCESS_FS_READ_DIR |
	unix.LANDLOCK_ACCESS_FS_WRITE_FILE |
	unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
	unix.LANDLOCK_ACCESS_FS_MAKE_REG |
	unix.LANDLOCK_ACCESS_FS_REFER

type landlockRulesetAttr struct {
	HandledAccessFS uint64
}

type landlockPathBeneathAttr struct {
	AllowedAccess uint64
	ParentFD      int32
}

func workerLandlockRestrict(workspaceRoot, selectedWorkspace string, textSearch bool) (unlock func(), err error) {
	return workerLandlockRestrictWithStage(workspaceRoot, selectedWorkspace, "", textSearch)
}

func workerLandlockRestrictTransfer(workspaceRoot, selectedWorkspace, transferRoot string) (func(), error) {
	return workerLandlockRestrictWithStage(workspaceRoot, selectedWorkspace, transferRoot, false)
}

func workerLandlockRestrictWithStage(workspaceRoot, selectedWorkspace, transferRoot string, textSearch bool) (unlock func(), err error) {
	// Landlock scopes the calling thread, not arbitrary goroutines. All
	// subsequent file operations must run on this same locked OS thread.
	runtime.LockOSThread()
	defer func() {
		if err != nil {
			// A failed setup returns a nil unlock callback. Release the
			// thread directly rather than calling that named result.
			runtime.UnlockOSThread()
		}
	}()

	// The kernel version/feature probe is required, not inferred from the
	// distribution name. ABI v2 adds REFER; older or disabled kernels fail
	// closed instead of relying on pathname checks for concurrent renames.
	abi, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, uintptr(unix.LANDLOCK_CREATE_RULESET_VERSION))
	if errno != 0 || abi < 2 {
		return nil, errors.New("workspace file operations require available Landlock ABI 2 or later")
	}
	root := filepath.Clean(workspaceRoot)
	selected := selectedWorkspace
	if !filepath.IsAbs(selected) {
		selected = filepath.Join(root, selected)
	}
	selected = filepath.Clean(selected)
	if rel, relErr := filepath.Rel(root, selected); relErr == nil {
		for _, component := range strings.Split(rel, string(filepath.Separator)) {
			if component == ".git" {
				return nil, errors.New("Git administrative directories are not valid worker workspace roots")
			}
		}
	}
	if !filepath.IsAbs(root) || !withinPath(root, selected) {
		return nil, errors.New("selected workspace lies outside configured workspace")
	}
	// The selected directory is checked through openat2 beneath the
	// configured root so that this rule cannot be anchored to an external
	// directory through symlink traversal.
	rootFD, openErr := unix.Openat2(unix.AT_FDCWD, root, &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if openErr != nil {
		return nil, fmt.Errorf("open configured workspace for sandbox: %w", openErr)
	}
	defer unix.Close(rootFD)
	relative, relErr := filepath.Rel(root, selected)
	if relErr != nil {
		return nil, relErr
	}
	selectedFD, openErr := unix.Openat2(rootFD, relative, &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV,
	})
	if openErr != nil {
		return nil, fmt.Errorf("open selected workspace for sandbox: %w", openErr)
	}
	defer unix.Close(selectedFD)

	stageFD := -1
	if transferRoot != "" {
		var stageErr error
		stageFD, stageErr = unix.Openat2(unix.AT_FDCWD, transferRoot, &unix.OpenHow{
			Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
			Resolve: unix.RESOLVE_NO_SYMLINKS,
		})
		if stageErr != nil {
			return nil, fmt.Errorf("open worker transfer staging: %w", stageErr)
		}
		defer unix.Close(stageFD)
	}
	handled := uint64(workerLandlockHandled)
	if abi >= 3 {
		handled |= unix.LANDLOCK_ACCESS_FS_TRUNCATE
	}
	// Landlock rules within one layer are additive; a rule tied only to the
	// selected directory would still allow writes if another process moved
	// the WHOLE selected directory outside the configured workspace. Stack
	// two independent rulesets so both containment decisions are mandatory:
	// configured Agent root AND explicitly selected workspace. This guards
	// both selected-root reparenting and nested-parent reparenting.
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("prevent privilege escalation in worker helper: %w", err)
	}
	for _, anchorFD := range []int{rootFD, selectedFD} {
		if err := applyWorkerLandlockLayer(anchorFD, stageFD, handled, textSearch); err != nil {
			return nil, err
		}
	}
	return runtime.UnlockOSThread, nil
}

// Each call creates an independent Landlock layer. A filesystem action must
// be permitted by every layer: the configured-root and selected-checkout
// bounds cannot be bypassed by reparenting one of these directories.
func applyWorkerLandlockLayer(anchorFD, stageFD int, handled uint64, textSearch bool) error {
	attr := landlockRulesetAttr{HandledAccessFS: handled}
	ruleset, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("create worker filesystem layer: %w", errno)
	}
	defer unix.Close(int(ruleset))
	rule := landlockPathBeneathAttr{AllowedAccess: handled, ParentFD: int32(anchorFD)}
	_, _, errno = unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, ruleset, uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&rule)), 0, 0, 0)
	if errno != 0 {
		return fmt.Errorf("add worker workspace confinement: %w", errno)
	}
	if stageFD >= 0 {
		// Same worker-only privileges for a state-dir staging subtree, added
		// to BOTH independent workspace containment layers. Stage is not
		// reachable through normal workspace_read/search structured tools.
		stage := landlockPathBeneathAttr{AllowedAccess: handled, ParentFD: int32(stageFD)}
		_, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, ruleset, uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&stage)), 0, 0, 0)
		if e != 0 {
			return fmt.Errorf("add worker transfer staging rights: %w", e)
		}
	}
	if textSearch {
		// The search executable and shared libraries are read-only exceptions
		// repeated in BOTH layers; they never extend workspace write rights.
		for _, candidate := range []string{"/usr/bin/rg", "/lib", "/lib64", "/usr/lib"} {
			resolved, err := filepath.EvalSymlinks(candidate)
			if err != nil {
				continue
			}
			if candidate == "/usr/bin/rg" && !trustedWorkspaceSearchExecutable(resolved) {
				return errors.New("system ripgrep executable is not trusted")
			}
			info, err := os.Stat(resolved)
			if err != nil {
				continue
			}
			fd, err := unix.Open(resolved, unix.O_PATH|unix.O_CLOEXEC, 0)
			if err != nil {
				return fmt.Errorf("open trusted search runtime: %w", err)
			}
			rights := uint64(unix.LANDLOCK_ACCESS_FS_READ_FILE)
			if info.IsDir() {
				rights |= unix.LANDLOCK_ACCESS_FS_READ_DIR
			}
			r := landlockPathBeneathAttr{AllowedAccess: rights, ParentFD: int32(fd)}
			_, _, ruleErr := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, ruleset, uintptr(unix.LANDLOCK_RULE_PATH_BENEATH), uintptr(unsafe.Pointer(&r)), 0, 0, 0)
			unix.Close(fd)
			if ruleErr != 0 {
				return fmt.Errorf("add trusted search runtime read-only rule: %w", ruleErr)
			}
		}
	}
	_, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, ruleset, 0, 0)
	if errno != 0 {
		return fmt.Errorf("apply worker filesystem confinement layer: %w", errno)
	}
	return nil
}
