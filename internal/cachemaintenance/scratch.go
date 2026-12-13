package cachemaintenance

// Managed scratch is explicitly allocated, worker-owned storage. It is not
// a general directory adoption/deletion API or a tenant isolation boundary.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	scratchRootName        = ".ai-server-agent-scratch"
	scratchRootStagePrefix = scratchRootName + ".init-"
	scratchStagePrefix     = ".allocating-"
	scratchRootMark        = ".scratch-root.json"
	scratchMark            = ".scratch.json"
	scratchData            = "data"
	scratchRetiring        = ".retiring-data"
	scratchMetaLimit       = 4096
	scratchDefaultRetain   = 24 * time.Hour
)

type scratchIdentity struct {
	Dev uint64 `json:"device"`
	Ino uint64 `json:"inode"`
}

func scratchID(info fs.FileInfo) scratchIdentity {
	s := info.Sys().(*syscall.Stat_t)
	return scratchIdentity{uint64(s.Dev), uint64(s.Ino)}
}

type scratchRootRecord struct {
	Version  int             `json:"version"`
	Identity scratchIdentity `json:"identity"`
}

type scratchRecord struct {
	Version      int             `json:"version"`
	ID           string          `json:"id"`
	Project      string          `json:"project,omitempty"`
	Work         string          `json:"work,omitempty"`
	Entry        scratchIdentity `json:"entry"`
	Data         scratchIdentity `json:"data_identity"`
	Created      time.Time       `json:"created"`
	Released     *time.Time      `json:"released,omitempty"`
	Retain       time.Duration   `json:"retain_ns"`
	PressureOnly bool            `json:"pressure_only"`
	Pinned       bool            `json:"pinned"`
	Retiring     bool            `json:"retiring"`
}

type scratchView struct {
	ID        string         `json:"id"`
	Path      string         `json:"path"`
	State     string         `json:"state"`
	Busy      bool           `json:"busy"`
	Reason    string         `json:"reason,omitempty"`
	Retention string         `json:"retention,omitempty"`
	Record    *scratchRecord `json:"record,omitempty"`
}

type scratchStore struct {
	root *os.Root
	path string
}

func scratchToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func validScratchID(id string) bool {
	if !strings.HasPrefix(id, "scratch-") || len(id) != len("scratch-")+32 {
		return false
	}
	b, err := hex.DecodeString(strings.TrimPrefix(id, "scratch-"))
	return err == nil && "scratch-"+hex.EncodeToString(b) == id
}

// Read and publish small metadata through the already-open directory. A
// missing, replaced or corrupt record never authorizes automatic cleanup.
func readScratchMeta(root *os.Root, name string, out any, required ...string) error {
	before, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() || !owned(before) || before.Mode().Perm()&0077 != 0 || before.Size() > scratchMetaLimit {
		return errors.New("invalid scratch metadata file")
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, info) || !info.Mode().IsRegular() || !owned(info) || info.Mode().Perm()&0077 != 0 || info.Size() > scratchMetaLimit {
		return errors.New("scratch metadata identity changed")
	}
	b, err := io.ReadAll(io.LimitReader(f, scratchMetaLimit+1))
	if err != nil {
		return err
	}
	if len(b) > scratchMetaLimit {
		return errors.New("scratch metadata too large")
	}
	// Zero-valued policy fields are valid, but an absent or null field
	// must not silently turn a pinned/retained entry into a candidate.
	if len(required) != 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			return err
		}
		for _, key := range required {
			if value, ok := fields[key]; !ok || string(value) == "null" {
				return fmt.Errorf("scratch metadata missing required field %s", key)
			}
		}
	}
	return json.Unmarshal(b, out)
}

func syncScratchDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func writeScratchMeta(root *os.Root, name string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(b) > scratchMetaLimit {
		return errors.New("scratch metadata exceeds 4096 bytes; shorten descriptive labels")
	}
	tmp := ".scratch-meta-" + scratchToken()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		return err
	}
	return syncScratchDir(root)
}

func openScratchDir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !owned(info) || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("not a private worker-owned scratch directory")
	}
	r, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := r.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		r.Close()
		return nil, errors.New("scratch directory identity changed")
	}
	return r, nil
}

// The Linux directory inode itself is the lease: there is no replaceable
// lockfile. Closing rather than explicitly unlocking preserves the lease
// across a child process which inherited the same open file description.
func scratchLease(root *os.Root, mode int) (*os.File, error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func scratchBusy(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN)
}

// Publish an initialized directory in one no-replace rename. Discovery
// never takes a lease on an unpublished resource name.
func publishScratchDir(parent *os.Root, staged, final string, entry *os.Root) error {
	if err := scratchDirMatches(parent, staged, entry); err != nil {
		return err
	}
	fd, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer fd.Close()
	return unix.Renameat2(int(fd.Fd()), staged, int(fd.Fd()), final, unix.RENAME_NOREPLACE)
}

func scratchDirMatches(parent *os.Root, name string, entry *os.Root) error {
	info, err := parent.Lstat(name)
	if err != nil {
		return err
	}
	actual, err := entry.Stat(".")
	if err != nil || !info.IsDir() || !owned(info) || info.Mode().Perm()&0077 != 0 || !os.SameFile(info, actual) {
		return errors.New("scratch directory identity changed")
	}
	return nil
}

// Concurrent first-use callers initialize independent, empty stages. The
// winning rename publishes the complete store. A losing caller removes
// only its own verified empty stage/marker, then opens the winner.
func initializeScratchRoot(ws *os.Root) (resultErr error) {
	stage := scratchRootStagePrefix + scratchToken()
	if err := ws.Mkdir(stage, 0700); err != nil {
		return err
	}
	published := false
	defer func() {
		if resultErr != nil && !published {
			resultErr = fmt.Errorf("inspect unpublished scratch store at %s: %w", filepath.Join(ws.Name(), stage), resultErr)
		}
	}()
	entry, err := openScratchDir(ws, stage)
	if err != nil {
		return err
	}
	defer entry.Close()
	info, err := entry.Stat(".")
	if err != nil {
		return err
	}
	if err := writeScratchMeta(entry, scratchRootMark, scratchRootRecord{1, scratchID(info)}); err != nil {
		return err
	}
	err = publishScratchDir(ws, stage, scratchRootName, entry)
	if errors.Is(err, fs.ErrExist) {
		if err := scratchDirMatches(ws, stage, entry); err != nil {
			return err
		}
		items, err := fs.ReadDir(entry.FS(), ".")
		if err != nil {
			return err
		}
		if len(items) != 1 || items[0].Name() != scratchRootMark {
			return errors.New("unexpected contents in unpublished scratch store")
		}
		// Never recursively remove a losing or unverified stage.
		if err := entry.Remove(scratchRootMark); err != nil {
			return err
		}
		if err := ws.Remove(stage); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	published = true // the stage no longer exists, even if parent sync fails
	if err := syncScratchDir(ws); err != nil {
		return fmt.Errorf("reconcile scratch store at %s: %w", filepath.Join(ws.Name(), scratchRootName), err)
	}
	return nil
}

func openScratchStore(workspace string, create bool, mounts []string) (*scratchStore, error) {
	if !filepath.IsAbs(workspace) {
		return nil, errors.New("absolute configured workspace required")
	}
	workspace = filepath.Clean(workspace)
	if err := realDir(workspace); err != nil {
		return nil, err
	}
	path := filepath.Join(workspace, scratchRootName)
	if m := nestedMount(workspace, path, mounts); m != "" {
		return nil, fmt.Errorf("scratch root crosses mount boundary: %s", m)
	}
	ws, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, err
	}
	defer ws.Close()
	before, err := os.Lstat(workspace)
	if err != nil {
		return nil, err
	}
	opened, err := ws.Stat(".")
	if err != nil || !before.IsDir() || !owned(before) || !os.SameFile(before, opened) {
		return nil, errors.New("workspace identity changed")
	}
	if create {
		_, err := ws.Lstat(scratchRootName)
		if errors.Is(err, fs.ErrNotExist) {
			if err := initializeScratchRoot(ws); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
	}
	r, err := openScratchDir(ws, scratchRootName)
	if err != nil {
		return nil, err
	}
	s := &scratchStore{r, path}
	info, err := r.Stat(".")
	if err == nil {
		var proof scratchRootRecord
		err = readScratchMeta(r, scratchRootMark, &proof)
		if err == nil && (proof.Version != 1 || proof.Identity != scratchID(info)) {
			err = errors.New("scratch root identity mismatch")
		}
	}
	if err != nil {
		r.Close()
		// Do not mistake an existing root with a missing marker for an absent root.
		return nil, fmt.Errorf("scratch root unverified at %s: %v; inspect before retrying", path, err)
	}
	return s, nil
}

func (s *scratchStore) checkRoot() error {
	if err := realDir(s.path); err != nil {
		return err
	}
	onDisk, err := os.Lstat(s.path)
	if err != nil {
		return err
	}
	opened, err := s.root.Stat(".")
	if err != nil || onDisk.Mode().Perm()&0077 != 0 || !os.SameFile(onDisk, opened) {
		return errors.New("scratch root changed")
	}
	var proof scratchRootRecord
	if err := readScratchMeta(s.root, scratchRootMark, &proof); err != nil {
		return err
	}
	if proof.Version != 1 || proof.Identity != scratchID(opened) {
		return errors.New("scratch root record changed")
	}
	return nil
}

func (s *scratchStore) checkEntry(id string, entry *os.Root) error {
	if err := s.checkRoot(); err != nil {
		return err
	}
	return scratchDirMatches(s.root, id, entry)
}

// Return the actual payload location. After a committed retirement a missing
// payload can be reconciled, but a missing/replaced normal payload cannot.
func (s *scratchStore) record(id string, entry *os.Root) (scratchRecord, string, error) {
	var r scratchRecord
	if err := s.checkEntry(id, entry); err != nil {
		return r, "", err
	}
	if err := readScratchMeta(entry, scratchMark, &r, "retain_ns", "pressure_only", "pinned", "retiring"); err != nil {
		return r, "", err
	}
	info, err := entry.Stat(".")
	if err != nil || r.Version != 1 || r.ID != id || r.Entry != scratchID(info) ||
		r.Created.IsZero() || r.Retain < 0 || (r.Released != nil && r.Released.Before(r.Created)) ||
		(r.Retiring && r.Released == nil) {
		return r, "", errors.New("scratch record mismatch")
	}
	name := ""
	for _, n := range []string{scratchData, scratchRetiring} {
		info, err := entry.Lstat(n)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return r, "", err
		}
		if name != "" || !info.IsDir() || !owned(info) || scratchID(info) != r.Data || (n == scratchRetiring && !r.Retiring) {
			return r, "", errors.New("scratch payload identity/layout changed")
		}
		name = n
	}
	if name == "" && !r.Retiring {
		return r, "", errors.New("scratch payload missing")
	}
	return r, name, nil
}

func scratchSnapshot(s *scratchStore, id string, r scratchRecord, name string, busy bool) scratchView {
	state := "open"
	switch {
	case r.Retiring:
		state = "retiring"
	case r.Released != nil:
		state = "released"
	}
	if name == "" {
		name = "."
	}
	return scratchView{ID: id, Path: filepath.Join(s.path, id, name), State: state, Busy: busy,
		Record: &r, Retention: r.Retain.String()}
}

func (s *scratchStore) create(project, work string, retain time.Duration, pressureOnly bool, now time.Time) (scratchView, error) {
	id := "scratch-" + scratchToken()
	r := scratchRecord{Version: 1, ID: id, Project: project, Work: work, Created: now.UTC(), Retain: retain, PressureOnly: pressureOnly}
	// Validate label size before leaving any allocation behind.
	b, err := json.Marshal(r)
	if err != nil || len(b) > scratchMetaLimit-256 {
		return scratchView{}, errors.New("scratch metadata too large; shorten descriptive labels")
	}
	if err := s.checkRoot(); err != nil {
		return scratchView{}, err
	}
	stage := scratchStagePrefix + id
	if err := s.root.Mkdir(stage, 0700); err != nil {
		return scratchView{}, err
	}
	v, err := s.initializeAndPublish(stage, &r)
	if err != nil {
		return scratchView{}, fmt.Errorf("reconcile allocation %s with scratch list (unpublished path if present: %s): %w", id, filepath.Join(s.path, stage), err)
	}
	return v, nil
}

// No normal resource name is visible until both payload and durable record
// exist and the exclusive resource lease is held. Unknown stages are never
// adopted or removed by discovery, including genuinely interrupted creates.
func (s *scratchStore) initializeAndPublish(stage string, r *scratchRecord) (scratchView, error) {
	entry, err := openScratchDir(s.root, stage)
	if err != nil {
		return scratchView{}, err
	}
	defer entry.Close()
	lease, err := scratchLease(entry, syscall.LOCK_EX)
	if err != nil {
		return scratchView{}, err
	}
	defer lease.Close()
	if err := entry.Mkdir(scratchData, 0700); err != nil {
		return scratchView{}, err
	}
	info, err := entry.Stat(".")
	if err != nil {
		return scratchView{}, err
	}
	r.Entry = scratchID(info)
	info, err = entry.Lstat(scratchData)
	if err != nil {
		return scratchView{}, err
	}
	r.Data = scratchID(info)
	if err := writeScratchMeta(entry, scratchMark, r); err != nil {
		return scratchView{}, err
	}
	if err := s.checkRoot(); err != nil {
		return scratchView{}, err
	}
	if err := publishScratchDir(s.root, stage, r.ID, entry); err != nil {
		return scratchView{}, err
	}
	if err := syncScratchDir(s.root); err != nil {
		return scratchView{}, fmt.Errorf("published allocation %s; inspect before retrying: %w", r.ID, err)
	}
	return scratchSnapshot(s, r.ID, *r, scratchData, false), nil
}

func scratchRootStage(name string) bool {
	token := strings.TrimPrefix(name, scratchRootStagePrefix)
	return token != name && len(token) == 32 && goHex(token)
}

func unknownScratchReason(name string) string {
	if strings.HasPrefix(name, scratchStagePrefix) && validScratchID(strings.TrimPrefix(name, scratchStagePrefix)) {
		return "unpublished scratch allocation; inspect manually if interrupted"
	}
	return "unregistered scratch entry"
}

func (s *scratchStore) inspect(id string) scratchView {
	v := scratchView{ID: id, Path: filepath.Join(s.path, id), State: "unknown"}
	if !validScratchID(id) {
		v.Reason = unknownScratchReason(id)
		return v
	}
	entry, err := openScratchDir(s.root, id)
	if err != nil {
		v.Reason = err.Error()
		return v
	}
	defer entry.Close()
	lease, err := scratchLease(entry, syscall.LOCK_EX)
	if err != nil && !scratchBusy(err) {
		v.Reason = err.Error()
		return v
	}
	busy := lease == nil
	if lease != nil {
		defer lease.Close()
	}
	r, name, err := s.record(id, entry)
	if err != nil {
		v.Busy = busy
		v.Reason = err.Error()
		return v
	}
	return scratchSnapshot(s, id, r, name, busy)
}

func (s *scratchStore) list(project, work string) ([]scratchView, error) {
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return nil, err
	}
	result := []scratchView{}
	for _, e := range entries {
		if e.Name() == scratchRootMark {
			continue
		}
		v := s.inspect(e.Name())
		if (project != "" || work != "") && (v.Record == nil || (project != "" && v.Record.Project != project) || (work != "" && v.Record.Work != work)) {
			continue
		}
		result = append(result, v)
	}
	return result, nil
}

func (s *scratchStore) withEntry(id string, mode int, action func(*os.Root, *os.File, scratchRecord, string) error) error {
	if !validScratchID(id) {
		return errors.New("invalid scratch resource ID; use scratch list")
	}
	entry, err := openScratchDir(s.root, id)
	if err != nil {
		return err
	}
	defer entry.Close()
	lease, err := scratchLease(entry, mode)
	if err != nil {
		if scratchBusy(err) {
			return errors.New("scratch resource busy; inspect and retry after active use/transition finishes")
		}
		return err
	}
	defer lease.Close()
	r, name, err := s.record(id, entry)
	if err != nil {
		return err
	}
	return action(entry, lease, r, name)
}

func (s *scratchStore) change(id, action string, now time.Time, retain *time.Duration, pressureOnly *bool) (v scratchView, err error) {
	err = s.withEntry(id, syscall.LOCK_EX, func(entry *os.Root, _ *os.File, r scratchRecord, name string) error {
		switch action {
		case "release":
			if r.Released == nil {
				active, err := workerUsesTree(filepath.Join(s.path, id))
				if err != nil {
					return err
				}
				if active {
					return errors.New("scratch has observed active worker use; release after work completes")
				}
				stamp := now.UTC()
				if stamp.Before(r.Created) {
					return errors.New("system clock precedes scratch creation; correct clock and retry")
				}
				r.Released = &stamp
			}
			if retain != nil {
				r.Retain = *retain
			}
			if pressureOnly != nil {
				r.PressureOnly = *pressureOnly
			}
		case "resume":
			// Managed deletion never begins before the payload is detached.
			// An interrupted intent with the original payload still in place
			// can therefore be cancelled by its owner.
			if r.Retiring && name != scratchData {
				return errors.New("payload retirement already started; pin and recover remaining files instead")
			}
			r.Retiring = false
			r.Released = nil
		case "pin":
			r.Pinned = true
		case "unpin":
			r.Pinned = false
		default:
			return errors.New("unknown scratch transition")
		}
		if err := writeScratchMeta(entry, scratchMark, r); err != nil {
			return err
		}
		v = scratchSnapshot(s, id, r, name, false)
		return nil
	})
	return
}

func (s *scratchStore) run(id string, argv []string, tmpdir bool, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	code := 0
	err := s.withEntry(id, syscall.LOCK_SH, func(_ *os.Root, lease *os.File, r scratchRecord, name string) error {
		if r.Released != nil {
			return errors.New("scratch released; resume it before running another command")
		}
		path := filepath.Join(s.path, id, name)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = append(os.Environ(), "AI_SERVER_AGENT_SCRATCH="+path)
		if tmpdir {
			cmd.Env = append(cmd.Env, "TMPDIR="+path, "GOTMPDIR="+path)
		}
		cmd.ExtraFiles = []*os.File{lease}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() >= 0 {
				code = exit.ExitCode()
				return nil
			}
			return err
		}
		return nil
	})
	return code, err
}

// The reserved wrapper only contains metadata and the explicitly disposable
// payload. Unexpected entries outside the payload are retained, not adopted.
func scratchLayout(entry *os.Root) error {
	items, err := fs.ReadDir(entry.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range items {
		switch e.Name() {
		case scratchMark, scratchData, scratchRetiring:
			continue
		}
		if strings.HasPrefix(e.Name(), ".scratch-meta-") && len(e.Name()) == len(".scratch-meta-")+32 && goHex(strings.TrimPrefix(e.Name(), ".scratch-meta-")) {
			info, err := e.Info()
			if err == nil && info.Mode().IsRegular() && owned(info) {
				continue
			}
		}
		return fmt.Errorf("unexpected entry outside disposable payload: %s", e.Name())
	}
	return nil
}

// scanScratch is read-only unless prepare is requested for an already
// detached, completely validated disposable payload.
func scanScratch(entry *os.Root, name string, prepare bool) (int64, bool, error) {
	if name == "" {
		return 0, false, nil
	}
	var total int64
	var needsWrite bool
	err := fs.WalkDir(entry.FS(), name, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == ".git" {
			return errors.New("scratch contains a Git checkout; preserve or remove it through its owning workflow")
		}
		// A bare repository does not have a .git directory. Only probe
		// the sibling layout when a HEAD entry was actually encountered.
		if d.Name() == "HEAD" && !d.IsDir() {
			parent := filepath.Dir(path)
			objects, objectErr := entry.Lstat(filepath.Join(parent, "objects"))
			refs, refErr := entry.Lstat(filepath.Join(parent, "refs"))
			if objectErr == nil && refErr == nil && objects.IsDir() && refs.IsDir() {
				return errors.New("scratch contains a possible bare Git repository; preserve or remove it through its owning workflow")
			}
			for _, e := range []error{objectErr, refErr} {
				if e != nil && !errors.Is(e, fs.ErrNotExist) {
					return e
				}
			}
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !owned(info) {
			return errors.New("scratch contains data owned by another user")
		}
		// WalkDir does not follow symlinks. RemoveAll retires the link itself.
		if info.IsDir() && info.Mode().Perm()&0200 == 0 {
			needsWrite = true
			if prepare {
				if err := scratchOwnerWrite(entry, path, info); err != nil {
					return err
				}
			}
		}
		total += allocated(info)
		return nil
	})
	return total, needsWrite, err
}

// Go module caches and other build tools can create readable/searchable
// directories without owner-write permission. In a verified detached payload,
// add only the missing owner-write bit, on the opened directory itself.
// Never chmod files, symlinks or an unverified replacement.
func scratchOwnerWrite(root *os.Root, path string, expected fs.FileInfo) error {
	if !expected.IsDir() || !owned(expected) {
		return errors.New("scratch directory ownership or type changed")
	}
	f, err := root.OpenFile(path, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return err
	}
	if !actual.IsDir() || !owned(actual) || !os.SameFile(expected, actual) {
		return errors.New("scratch directory identity changed before removal preparation")
	}
	if actual.Mode().Perm()&0200 != 0 {
		return nil
	}
	return f.Chmod(actual.Mode() | 0200)
}

// Retire only an explicitly released entry. The metadata commit precedes
// the rename/removal, so an interrupted apply can reconcile the same payload
// rather than treating disappearance or a replacement as a fresh candidate.
func cleanScratch(now time.Time, s *scratchStore, id string, mounts []string, o maintenanceOptions) (item cleanupItem, resultErr error) {
	measured := false
	item = cleanupItem{Kind: "managed-scratch", Path: filepath.Join(s.path, id), Status: "skipped", ResourceID: id, SizeMeasured: &measured}
	if !validScratchID(id) {
		item.Reason = unknownScratchReason(id)
		return
	}
	if containsMount(item.Path, mounts) {
		item.Reason = "scratch contains a mount"
		return
	}
	entry, err := openScratchDir(s.root, id)
	if err != nil {
		item.Reason = err.Error()
		return
	}
	defer entry.Close()
	lease, err := scratchLease(entry, syscall.LOCK_EX)
	if err != nil {
		item.Reason = err.Error()
		if scratchBusy(err) {
			item.Status = "retained"
			item.Reason = "active scratch lease or transition"
		}
		return
	}
	defer lease.Close()
	r, name, err := s.record(id, entry)
	if err != nil {
		item.Reason = err.Error()
		return
	}
	item.Status = "retained"
	switch {
	case r.Pinned:
		item.Reason = "pinned"
		return
	case r.Released == nil:
		item.Reason = "not explicitly released"
		return
	case now.Before(r.Released.Add(r.Retain)):
		item.Reason = "retention period not elapsed"
		return
	}
	if r.PressureOnly && !r.Retiring {
		d, err := diskAt(s.path)
		if err != nil {
			return item, err
		}
		if !o.pressured(d) {
			item.Reason = "no filesystem pressure"
			return
		}
	}
	if err := scratchLayout(entry); err != nil {
		item.Reason = err.Error()
		return
	}
	active, err := workerUsesTree(item.Path)
	if err != nil {
		return item, err
	}
	if active {
		item.Reason = "observed active worker use"
		return
	}
	size, _, err := scanScratch(entry, name, false)
	if err != nil {
		item.Reason = err.Error()
		return
	}
	item.Bytes, item.Planned = size, size
	measured = true
	item.Status = "eligible"
	item.Reason = "explicitly released disposable scratch"
	if !o.apply {
		return
	}
	// Fresh inventory/identity check at the destructive boundary. The lease
	// excludes cooperating uses, not arbitrary native processes or mounts.
	mounts, err = mountPoints()
	if err != nil {
		return item, err
	}
	if nestedMount(o.workspace, s.path, mounts) != "" || containsMount(item.Path, mounts) {
		item.Status, item.Reason = "deferred", "scratch mount boundary changed"
		return
	}
	r, name, err = s.record(id, entry)
	if err != nil {
		item.Status, item.Reason = "deferred", err.Error()
		return
	}
	if r.Pinned || r.Released == nil || now.Before(r.Released.Add(r.Retain)) {
		item.Status, item.Reason = "deferred", "scratch retention or preservation changed"
		return
	}
	if r.PressureOnly && !r.Retiring {
		d, err := diskAt(s.path)
		if err != nil {
			return item, err
		}
		if !o.pressured(d) {
			item.Status, item.Reason = "deferred", "filesystem pressure relieved"
			return
		}
	}
	if err := scratchLayout(entry); err != nil {
		item.Status, item.Reason = "deferred", err.Error()
		return
	}
	active, err = workerUsesTree(item.Path)
	if err != nil {
		return item, err
	}
	if active {
		item.Status, item.Reason = "deferred", "observed worker use became active"
		return
	}
	if !r.Retiring {
		r.Retiring = true
		if err := writeScratchMeta(entry, scratchMark, r); err != nil {
			return item, err
		}
	}
	if name == scratchData {
		// A same-directory no-replace rename detaches the intended payload
		// before deletion. Verify the moved inode, not just its former name.
		if err := unix.Renameat2(int(lease.Fd()), scratchData, int(lease.Fd()), scratchRetiring, unix.RENAME_NOREPLACE); err != nil {
			return item, err
		}
		if err := syncScratchDir(entry); err != nil {
			return item, err
		}
		r, name, err = s.record(id, entry)
		if err != nil {
			return item, err
		}
	}
	if name != "" {
		// Revalidate mounts and payload contents after detachment.
		mounts, err = mountPoints()
		if err != nil {
			return item, err
		}
		if nestedMount(o.workspace, s.path, mounts) != "" || containsMount(item.Path, mounts) {
			return item, errors.New("scratch mount appeared during retirement")
		}
		// Pin the payload's directory identity and confine any removal
		// preparation to that root, not the resource wrapper or its peers.
		payload, err := entry.OpenRoot(name)
		if err != nil {
			return item, err
		}
		defer payload.Close()
		info, err := payload.Stat(".")
		if err != nil {
			return item, err
		}
		if name != scratchRetiring || !r.Retiring || !owned(info) || scratchID(info) != r.Data {
			return item, errors.New("detached scratch payload identity changed")
		}
		var needsWrite bool
		size, needsWrite, err = scanScratch(payload, ".", false)
		if err != nil {
			return item, err
		}
		// Writable trees take the existing path. Only a proven read-only
		// directory warrants an extra, scoped preparation pass.
		if needsWrite {
			if _, _, err := scanScratch(payload, ".", true); err != nil {
				return item, fmt.Errorf("prepare detached scratch removal: %w", err)
			}
		}
		if _, current, err := s.record(id, entry); err != nil {
			return item, err
		} else if current != name {
			return item, errors.New("detached scratch payload changed before removal")
		}
		if err := entry.RemoveAll(name); err != nil {
			return item, err
		}
		item.Removed = size
	}
	if err := syncScratchDir(entry); err != nil {
		return item, err
	}
	if _, remaining, err := s.record(id, entry); err != nil {
		return item, err
	} else if remaining != "" {
		return item, errors.New("scratch payload still present after retirement")
	}
	if err := scratchLayout(entry); err != nil {
		return item, err
	}
	entries, err := fs.ReadDir(entry.FS(), ".")
	if err != nil {
		return item, err
	}
	for _, e := range entries {
		if e.Name() != scratchMark {
			// No recursive removal outside the verified payload.
			if err := entry.Remove(e.Name()); err != nil {
				return item, err
			}
		}
	}
	if err := entry.Remove(scratchMark); err != nil {
		return item, err
	}
	if err := s.root.Remove(id); err != nil {
		// Preserve recoverability if the verified directory was not empty.
		if s.checkEntry(id, entry) == nil {
			err = errors.Join(err, writeScratchMeta(entry, scratchMark, r))
		}
		return item, err
	}
	if err := syncScratchDir(s.root); err != nil {
		return item, err
	}
	item.Status = "cleaned"
	return
}

func maintainScratch(now time.Time, mounts []string, o maintenanceOptions, add func(cleanupItem, error)) {
	s, err := openScratchStore(o.workspace, false, mounts)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && o.scratchID == "" {
			return
		}
		item := cleanupItem{Kind: "managed-scratch", Path: filepath.Join(o.workspace, scratchRootName), Status: "skipped", Reason: err.Error()}
		if o.scratchID != "" {
			measured := false
			item.Path = filepath.Join(item.Path, o.scratchID)
			item.ResourceID, item.SizeMeasured = o.scratchID, &measured
		}
		add(item, nil)
		return
	}
	defer s.root.Close()
	if o.scratchID != "" {
		item, err := cleanScratch(now, s, o.scratchID, mounts, o)
		add(item, err)
		return
	}
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		add(cleanupItem{Kind: "managed-scratch", Path: s.path}, err)
		return
	}
	for _, e := range entries {
		if e.Name() != scratchRootMark {
			item, err := cleanScratch(now, s, e.Name(), mounts, o)
			add(item, err)
		}
	}
}

// ScratchHelpCommand is the native CLI entrypoint for model-facing discovery.
const ScratchHelpCommand = "ai-server-agent scratch --help"

// ScratchUsageHint is shared by the worker execution tools.
const ScratchUsageHint = "Prefer managed Scratch for disposable artifacts across calls; see " + ScratchHelpCommand + ". scratch run --tmpdir sets TMPDIR/GOTMPDIR; ordinary execution does not automatically set them."

// ScratchLifecycleHint is shared by MCP instructions and environment guidance.
const ScratchLifecycleHint = "Use workspaces for persistent project files and prefer managed Scratch for disposable artifacts. Preserve required evidence and release Scratch when no longer needed. See " + ScratchHelpCommand + "."

const scratchUsage = "usage: ai-server-agent scratch [create|list|status|run|release|resume|pin|unpin] --workspace PATH ..."

const scratchReleaseTimingHelp = `First release starts retention. Omitted release flags preserve stored settings.
Repeated release keeps the original release timestamp. Zero or elapsed retention
can make the resource eligible on the next maintenance pass.`

func printScratchHelp(w io.Writer) {
	fmt.Fprintf(w, `%s

For explicitly disposable output needed across commands or chats. Ordinary
commands and worktrees need no registration. Use the configured absolute
worker workspace (agent_environment.workspace_dir), not the project CWD.

  create --workspace PATH [--project LABEL] [--work LABEL] [--retain DURATION] [--pressure-only]
  list --workspace PATH [--project LABEL] [--work LABEL]
  status|resume|pin|unpin --workspace PATH --id ID
  run --workspace PATH --id ID [--tmpdir] -- COMMAND [ARGS...]
  release --workspace PATH --id ID [--retain DURATION] [--pressure-only=true|false]

Run as the worker, not root. Create returns JSON id/path. If its response is
lost, list by project/work and reconcile the ID before creating again; labels
are non-secret descriptions, not unique keys or authority. List/status are
read-only. Check state, busy and reason, not just exit status; unfiltered
list also reports unknown entries.
Run supplies AI_SERVER_AGENT_SCRATCH and holds a cooperating foreground lease;
--tmpdir additionally sets command-local TMPDIR/GOTMPDIR.

Copy required evidence out or pin it. Release only after all consumers finish;
disconnect or elapsed time is not completion, and detached native consumers
are not fully tracked. Creation defaults: retention %s, pressure-only off.
%s
Pressure-only also requires pressure before retirement begins.
Resume reopens released work before detachment. Pin prevents reclamation;
unpin removes that protection, not other eligibility conditions. Preserve
unknown or busy state. If retirement is partial, pin and recover needed
files; a detached payload is not an intact workspace.

Existing enabled maintenance reclaims eligible resources. Use
ai-server-agent cache maintenance --workspace PATH for a read-only preview.
For one resource, add --scratch-id ID to preview only that ID; then add
--apply to retire only that resource if eligible. Existing release, retention,
pressure, pin, lease and identity checks still apply. Without --scratch-id,
--apply acts on ALL eligible targets, including native caches.
Do not adopt old folders. Keep needed source, credentials, backups and databases
outside disposable payloads. See each action's --help for its flags.
`, scratchUsage, scratchDefaultRetain, scratchReleaseTimingHelp)
}

// Scratch uses the existing worker CLI/Job transports; no new MCP family
// or background scheduler. The maintenance CLI remains the sole cleaner.
func RunScratch(args []string, stdout, stderr io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintln(stderr, "scratch:", err)
		return 1
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, scratchUsage+"; see "+ScratchHelpCommand)
		return 2
	}
	if helpFlag(args) || (len(args) == 1 && args[0] == "help") {
		printScratchHelp(stdout)
		return 0
	}
	action := args[0]
	f := flag.NewFlagSet("scratch "+action, flag.ContinueOnError)
	f.SetOutput(stderr)
	workspace := f.String("workspace", "", "configured absolute worker workspace")
	var id, project, work string
	var retain time.Duration
	var pressureOnly, tmpdir bool
	switch action {
	case "create", "list":
		f.StringVar(&project, "project", "", "non-secret project label")
		f.StringVar(&work, "work", "", "non-secret work label")
	case "status", "run", "release", "resume", "pin", "unpin":
		f.StringVar(&id, "id", "", "scratch ID from create/list")
	default:
		return fail(errors.New("unknown scratch action; see " + ScratchHelpCommand))
	}
	switch action {
	case "create":
		f.DurationVar(&retain, "retain", scratchDefaultRetain, "initial retention after explicit release (0s: next eligible pass)")
		f.BoolVar(&pressureOnly, "pressure-only", false, "clean only under configured filesystem pressure (off unless enabled)")
	case "release":
		// Omitted flags are not applied: Visit below supplies only explicit
		// overrides. Use zero parser placeholders, not misleading defaults
		// in flag help for settings whose values belong to the resource.
		f.DurationVar(&retain, "retain", 0, "override stored retention (omit to preserve; 0s: next eligible pass)")
		f.BoolVar(&pressureOnly, "pressure-only", false, "override stored pressure-only policy (omit to preserve; use =false to disable)")
		f.Usage = func() {
			fmt.Fprintf(f.Output(), "Usage of %s:\n%s\n", f.Name(), scratchReleaseTimingHelp)
			f.PrintDefaults()
		}
	}
	if action == "run" {
		f.BoolVar(&tmpdir, "tmpdir", false, "also set command-local TMPDIR and GOTMPDIR")
	}
	if helpFlag(args[1:]) {
		f.SetOutput(stdout)
		f.Usage()
		return 0
	}
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if os.Geteuid() == 0 {
		return fail(errors.New("scratch must run as the worker, not root"))
	}
	if !filepath.IsAbs(*workspace) || retain < 0 || (action == "run" && f.NArg() == 0) || (action != "run" && f.NArg() != 0) ||
		(action != "create" && action != "list" && !validScratchID(id)) {
		fmt.Fprintln(stderr, "scratch: invalid options; use --help for the selected action")
		return 2
	}
	mounts, err := mountPoints()
	if err != nil {
		return fail(err)
	}
	s, err := openScratchStore(*workspace, action == "create", mounts)
	if action == "list" && errors.Is(err, fs.ErrNotExist) {
		if err := json.NewEncoder(stdout).Encode([]scratchView{}); err != nil {
			return fail(err)
		}
		return 0
	}
	if err != nil {
		return fail(err)
	}
	defer s.root.Close()
	var out any
	switch action {
	case "create":
		out, err = s.create(project, work, retain, pressureOnly, time.Now())
	case "list":
		out, err = s.list(project, work)
	case "status":
		out = s.inspect(id)
	case "run":
		code, err := s.run(id, f.Args(), tmpdir, os.Stdin, stdout, stderr)
		if err != nil {
			return fail(err)
		}
		return code
	default:
		var retainArg *time.Duration
		var pressureArg *bool
		f.Visit(func(fl *flag.Flag) {
			switch fl.Name {
			case "retain":
				retainArg = &retain
			case "pressure-only":
				pressureArg = &pressureOnly
			}
		})
		out, err = s.change(id, action, time.Now(), retainArg, pressureArg)
	}
	if err != nil {
		return fail(err)
	}
	if err := json.NewEncoder(stdout).Encode(out); err != nil {
		return fail(err)
	}
	return 0
}
