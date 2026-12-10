package cachemaintenance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func scratchFixture(t *testing.T) (*scratchStore, maintenanceOptions) {
	t.Helper()
	o := fixturePolicy(t)
	s, err := openScratchStore(o.workspace, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.root.Close() })
	return s, o
}

func newScratch(t *testing.T, s *scratchStore, now time.Time, retain time.Duration, pressure bool) scratchView {
	t.Helper()
	v, err := s.create("example/project", "issue-303", retain, pressure, now)
	if err != nil || v.State != "open" || v.Record == nil || !validScratchID(v.ID) {
		t.Fatalf("create: %+v %v", v, err)
	}
	return v
}

func scratchChange(t *testing.T, s *scratchStore, id, action string, now time.Time) scratchView {
	t.Helper()
	v, err := s.change(id, action, now, nil, nil)
	if err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	return v
}

func scratchClean(t *testing.T, s *scratchStore, id string, now time.Time, o maintenanceOptions, mounts ...string) cleanupItem {
	t.Helper()
	v, err := cleanScratch(now, s, id, mounts, o)
	if err != nil {
		t.Fatalf("clean: %+v %v", v, err)
	}
	return v
}

func TestScratchLifecycle(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, time.Hour, false)
	var stdout, stderr bytes.Buffer
	code, err := s.run(v.ID, []string{"sh", "-c", `test "$TMPDIR" = "$AI_SERVER_AGENT_SCRATCH" && test "$GOTMPDIR" = "$TMPDIR" && printf 'artifact' > "$TMPDIR/result" && printf 'native-output'; exit 23`}, true, nil, &stdout, &stderr)
	if err != nil || code != 23 || stdout.String() != "native-output" || stderr.Len() != 0 {
		t.Fatalf("run: %d %v %q %q", code, err, stdout.String(), stderr.String())
	}
	present(t, filepath.Join(v.Path, "result"))
	recovered, err := openScratchStore(o.workspace, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.root.Close()
	list, err := recovered.list("example/project", "issue-303")
	if err != nil || len(list) != 1 || list[0].ID != v.ID || list[0].Path != v.Path {
		t.Fatalf("recovery: %+v %v", list, err)
	}
	evidence := filepath.Join(o.workspace, "evidence")
	b, err := os.ReadFile(filepath.Join(v.Path, "result"))
	if err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, evidence, b)
	o.apply = true
	if got := scratchClean(t, recovered, v.ID, now.Add(48*time.Hour), o); got.Status != "retained" || !strings.Contains(got.Reason, "not explicitly released") {
		t.Fatalf("unreleased: %+v", got)
	}
	stamp := now.Add(time.Second)
	released := scratchChange(t, recovered, v.ID, "release", stamp)
	if released.State != "released" || released.Record.Released == nil {
		t.Fatalf("release: %+v", released)
	}
	if _, err := recovered.run(v.ID, []string{"true"}, false, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("run admitted released resource")
	}
	if got := scratchClean(t, recovered, v.ID, stamp.Add(30*time.Minute), o); got.Status != "retained" || !strings.Contains(got.Reason, "retention") {
		t.Fatalf("retention: %+v", got)
	}
	scratchChange(t, recovered, v.ID, "pin", stamp)
	if got := scratchClean(t, recovered, v.ID, stamp.Add(2*time.Hour), o); got.Reason != "pinned" {
		t.Fatalf("pin: %+v", got)
	}
	scratchChange(t, recovered, v.ID, "unpin", stamp)
	scratchChange(t, recovered, v.ID, "resume", stamp)
	if got := recovered.inspect(v.ID); got.State != "open" || got.Record.Released != nil {
		t.Fatalf("resume: %+v", got)
	}
	scratchChange(t, recovered, v.ID, "release", stamp)
	o.apply = false
	metaPath := filepath.Join(filepath.Dir(v.Path), scratchMark)
	before, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := scratchClean(t, recovered, v.ID, stamp.Add(2*time.Hour), o); got.Status != "eligible" || got.Planned <= 0 || got.Removed != 0 || got.SizeMeasured == nil || !*got.SizeMeasured {
		t.Fatalf("preview: %+v", got)
	}
	after, err := os.ReadFile(metaPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("preview modified metadata: %v", err)
	}
	o.apply = true
	if got := scratchClean(t, recovered, v.ID, stamp.Add(2*time.Hour), o); got.Status != "cleaned" || got.Removed <= 0 {
		t.Fatalf("apply: %+v", got)
	}
	absent(t, filepath.Dir(v.Path))
	present(t, evidence)
	if got := recovered.inspect(v.ID); got.State != "unknown" {
		t.Fatalf("removed ID: %+v", got)
	}
}

func TestScratchPressureAndUnregistered(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, true)
	fixtureWrite(t, filepath.Join(v.Path, "result"), []byte("disposable"))
	scratchChange(t, s, v.ID, "release", now)
	unknown := filepath.Join(s.path, "old-project-output", "keep")
	fixtureWrite(t, unknown, []byte("unregistered"))
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Reason != "no filesystem pressure" {
		t.Fatalf("pressure-only: %+v", got)
	}
	if got := scratchClean(t, s, "old-project-output", now, o); got.Status != "skipped" {
		t.Fatalf("unregistered: %+v", got)
	}
	present(t, unknown)
	o.minFree = 1 << 30
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
		t.Fatalf("pressure apply: %+v", got)
	}
	present(t, unknown)
}

func TestScratchUnsafeIdentityAndMount(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	o.apply = true
	t.Run("replacement", func(t *testing.T) {
		v := newScratch(t, s, now, 0, false)
		scratchChange(t, s, v.ID, "release", now)
		if err := os.Rename(v.Path, v.Path+"-original"); err != nil {
			t.Fatal(err)
		}
		keep := filepath.Join(v.Path, "replacement")
		fixtureWrite(t, keep, []byte("preserve"))
		if got := scratchClean(t, s, v.ID, now, o); got.Status == "cleaned" || !strings.Contains(got.Reason, "identity") {
			t.Fatalf("replacement: %+v", got)
		}
		present(t, keep)
	})
	t.Run("missing-record", func(t *testing.T) {
		v := newScratch(t, s, now, 0, false)
		scratchChange(t, s, v.ID, "release", now)
		fixtureWrite(t, filepath.Join(filepath.Dir(v.Path), scratchMark), []byte("{"))
		if got := scratchClean(t, s, v.ID, now, o); got.Status != "skipped" {
			t.Fatalf("corruption: %+v", got)
		}
		present(t, v.Path)
	})
	t.Run("mount", func(t *testing.T) {
		v := newScratch(t, s, now, 0, false)
		scratchChange(t, s, v.ID, "release", now)
		if got := scratchClean(t, s, v.ID, now, o, filepath.Join(v.Path, "bind")); got.Status != "skipped" || !strings.Contains(got.Reason, "mount") {
			t.Fatalf("mount: %+v", got)
		}
		present(t, v.Path)
		if store, err := openScratchStore(o.workspace, false, []string{s.path}); err == nil {
			store.root.Close()
			t.Fatal("mounted scratch root accepted")
		}
	})
	t.Run("symlink-and-unexpected", func(t *testing.T) {
		v := newScratch(t, s, now, 0, false)
		outside := filepath.Join(o.workspace, "ordinary")
		fixtureWrite(t, outside, []byte("keep"))
		if err := os.Symlink(outside, filepath.Join(v.Path, "link")); err != nil {
			t.Fatal(err)
		}
		scratchChange(t, s, v.ID, "release", now)
		keep := filepath.Join(filepath.Dir(v.Path), "unregistered")
		fixtureWrite(t, keep, []byte("keep"))
		if got := scratchClean(t, s, v.ID, now, o); !strings.Contains(got.Reason, "unexpected entry") {
			t.Fatalf("unexpected: %+v", got)
		}
		present(t, keep)
		if err := os.Remove(keep); err != nil {
			t.Fatal(err)
		}
		if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
			t.Fatalf("symlink: %+v", got)
		}
		present(t, outside)
	})
	t.Run("git-checkout", func(t *testing.T) {
		v := newScratch(t, s, now, 0, false)
		fixtureWrite(t, filepath.Join(v.Path, ".git", "HEAD"), []byte("ref: refs/heads/main\n"))
		locked := filepath.Join(v.Path, "before-git")
		fixtureWrite(t, filepath.Join(locked, "artifact"), []byte("keep"))
		if err := os.Chmod(locked, 0555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0755) })
		scratchChange(t, s, v.ID, "release", now)
		if got := scratchClean(t, s, v.ID, now, o); !strings.Contains(got.Reason, "Git checkout") {
			t.Fatalf("Git: %+v", got)
		}
		present(t, filepath.Join(v.Path, ".git", "HEAD"))
		if info, err := os.Stat(locked); err != nil || info.Mode().Perm() != 0555 {
			t.Fatalf("excluded payload directory mode changed: %v %v", info, err)
		}
	})
}

func TestScratchIncompletePolicyDoesNotAuthorizeCleanup(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	o.apply = true
	for _, key := range []string{"retain_ns", "pressure_only", "pinned", "retiring"} {
		v := newScratch(t, s, now, 0, false)
		scratchChange(t, s, v.ID, "release", now)
		path := filepath.Join(filepath.Dir(v.Path), scratchMark)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		for _, null := range []bool{false, true} {
			if null {
				fields[key] = json.RawMessage("null")
			} else {
				delete(fields, key)
			}
			b, err = json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			fixtureWrite(t, path, b)
			if got := scratchClean(t, s, v.ID, now, o); got.Status != "skipped" || !strings.Contains(got.Reason, key) {
				t.Fatalf("missing policy %s: %+v", key, got)
			}
			present(t, v.Path)
		}
	}
}

func TestScratchBareRepositoryPreserved(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	repo := filepath.Join(v.Path, "bare")
	if out, err := exec.Command("git", "init", "--bare", repo).CombinedOutput(); err != nil {
		t.Fatalf("fixture Git init: %v %s", err, out)
	}
	scratchChange(t, s, v.ID, "release", now)
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); !strings.Contains(got.Reason, "bare Git repository") {
		t.Fatalf("bare repository: %+v", got)
	}
	present(t, filepath.Join(repo, "HEAD"))
}

func TestScratchReadOnlyDirectoryRetirement(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	locked := filepath.Join(v.Path, "mod-cache", "module@v1")
	nested := filepath.Join(locked, "nested")
	fixtureWrite(t, filepath.Join(nested, "artifact"), []byte("disposable"))
	outside := filepath.Join(o.workspace, "ordinary")
	fixtureWrite(t, filepath.Join(outside, "keep"), []byte("preserve"))
	if err := os.Symlink(outside, filepath.Join(nested, "outside-link")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{nested, locked, outside, v.Path} {
		if err := os.Chmod(dir, 0555); err != nil {
			t.Fatal(err)
		}
		dir := dir
		t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
	}
	checkMode := func(path string, want fs.FileMode) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("mode %s: %v %v", path, info, err)
		}
	}
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "retained" {
		t.Fatalf("open: %+v", got)
	}
	checkMode(locked, 0555)
	scratchChange(t, s, v.ID, "release", now)
	scratchChange(t, s, v.ID, "pin", now)
	if got := scratchClean(t, s, v.ID, now, o); got.Reason != "pinned" {
		t.Fatalf("pinned: %+v", got)
	}
	checkMode(nested, 0555)
	scratchChange(t, s, v.ID, "unpin", now)
	o.apply = false
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "eligible" {
		t.Fatalf("preview: %+v", got)
	}
	checkMode(locked, 0555)
	checkMode(nested, 0555)
	checkMode(v.Path, 0555)
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
		t.Fatalf("apply: %+v", got)
	}
	absent(t, filepath.Dir(v.Path))
	checkMode(outside, 0555)
	present(t, filepath.Join(outside, "keep"))
}

// Unreadable directories are not proven disposable by inventory. Preserve
// their contents and metadata rather than silently changing their modes.
func TestScratchUninspectableDirectoryPreserved(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires unprivileged worker")
	}
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	locked := filepath.Join(v.Path, "unreadable")
	fixtureWrite(t, filepath.Join(locked, "keep"), []byte("fixture"))
	if err := os.Chmod(locked, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	scratchChange(t, s, v.ID, "release", now)
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Status == "cleaned" {
		t.Fatalf("uninspectable payload: %+v", got)
	}
	if v := s.inspect(v.ID); v.State != "released" {
		t.Fatalf("unexpected retirement: %+v", v)
	}
	info, err := os.Stat(locked)
	if err != nil || info.Mode().Perm() != 0 {
		t.Fatalf("unexpected mode: %v %v", info, err)
	}
	if err := os.Chmod(locked, 0700); err != nil {
		t.Fatal(err)
	}
	present(t, filepath.Join(locked, "keep"))
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
		t.Fatalf("retry: %+v", got)
	}
}

func TestScratchCancelUndetachedRetirement(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	fixtureWrite(t, filepath.Join(v.Path, "artifact"), []byte("intact"))
	scratchChange(t, s, v.ID, "release", now)
	if err := s.withEntry(v.ID, syscall.LOCK_EX, func(entry *os.Root, _ *os.File, r scratchRecord, _ string) error {
		r.Retiring = true
		return writeScratchMeta(entry, scratchMark, r)
	}); err != nil {
		t.Fatal(err)
	}
	if got := scratchChange(t, s, v.ID, "resume", now); got.State != "open" || got.Record.Retiring {
		t.Fatalf("cancel intent: %+v", got)
	}
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "retained" {
		t.Fatalf("resumed: %+v", got)
	}
	present(t, filepath.Join(v.Path, "artifact"))
}

func TestScratchRootNeverAdopts(t *testing.T) {
	workspace := t.TempDir()
	if s, err := openScratchStore(workspace, false, nil); !errors.Is(err, os.ErrNotExist) {
		if s != nil {
			s.root.Close()
		}
		t.Fatalf("missing root: %v", err)
	}
	path := filepath.Join(workspace, scratchRootName)
	absent(t, path)
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, filepath.Join(path, "existing"), []byte("keep"))
	if s, err := openScratchStore(workspace, true, nil); err == nil {
		s.root.Close()
		t.Fatal("unregistered root adopted")
	}
	present(t, filepath.Join(path, "existing"))
	absent(t, filepath.Join(path, scratchRootMark))
	other := t.TempDir()
	alias := filepath.Join(other, scratchRootName)
	if err := os.Symlink(path, alias); err != nil {
		t.Fatal(err)
	}
	if s, err := openScratchStore(other, true, nil); err == nil {
		s.root.Close()
		t.Fatal("symlinked root adopted")
	}
	present(t, filepath.Join(path, "existing"))
}

// Exercise the exact pre-publication window: discovery must not take the
// allocation lease, and both preview and apply must preserve the stage.
func TestScratchAllocationPublication(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	r := scratchRecord{Version: 1, ID: "scratch-" + scratchToken(), Project: "publication", Work: "fixture", Created: now.UTC()}
	stage := scratchStagePrefix + r.ID
	if err := s.root.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	interruptedID := "scratch-" + scratchToken()
	interruptedStage := scratchStagePrefix + interruptedID
	interrupted := filepath.Join(s.path, interruptedStage)
	fixtureWrite(t, filepath.Join(interrupted, scratchMark), []byte("{"))
	unknown := filepath.Join(s.path, "unregistered")
	fixtureWrite(t, filepath.Join(unknown, "keep"), []byte("keep"))

	assertDiscovery := func() {
		t.Helper()
		entries, err := s.list("", "")
		if err != nil {
			t.Fatal(err)
		}
		stages := map[string]bool{}
		for _, v := range entries {
			if validScratchID(v.ID) {
				t.Fatalf("unpublished final ID visible: %+v", v)
			}
			if v.ID == stage || v.ID == interruptedStage {
				if v.State != "unknown" || v.Busy || !strings.Contains(v.Reason, "unpublished") {
					t.Fatalf("stage status: %+v", v)
				}
				stages[v.ID] = true
			}
		}
		if len(stages) != 2 {
			t.Fatalf("missing unpublished stages: %v", stages)
		}
		if filtered, err := s.list("publication", "fixture"); err != nil || len(filtered) != 0 {
			t.Fatalf("unpublished resource found by label: %+v %v", filtered, err)
		}
		for _, apply := range []bool{false, true} {
			o.apply = apply
			seen := map[string]bool{}
			maintainScratch(now, nil, o, func(item cleanupItem, err error) {
				if err != nil || item.Status != "skipped" {
					t.Fatalf("discovery: %+v %v", item, err)
				}
				seen[item.ResourceID] = true
			})
			if !seen[stage] || !seen[interruptedStage] || !seen["unregistered"] {
				t.Fatalf("incomplete discovery: %v", seen)
			}
		}
		absent(t, filepath.Join(s.path, r.ID))
		present(t, filepath.Join(s.path, stage))
		present(t, interrupted)
		present(t, unknown)
	}
	// Before the creator acquires its lease.
	assertDiscovery()
	entry, err := openScratchDir(s.root, stage)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := scratchLease(entry, syscall.LOCK_EX)
	if err != nil {
		entry.Close()
		t.Fatal(err)
	}
	// Discovery while the unpublished inode is leased, before metadata exists.
	assertDiscovery()
	lease.Close()
	entry.Close()
	v, err := s.initializeAndPublish(stage, &r)
	if err != nil || v.ID != r.ID || v.State != "open" {
		t.Fatalf("publish: %+v %v", v, err)
	}
	absent(t, filepath.Join(s.path, stage))
	present(t, v.Path)
	recovered, err := openScratchStore(o.workspace, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.root.Close()
	list, err := recovered.list("publication", "fixture")
	if err != nil || len(list) != 1 || list[0].ID != r.ID || list[0].Record == nil {
		t.Fatalf("recover published ID: %+v %v", list, err)
	}
	// A lost or malformed unpublished allocation is reported and preserved;
	// a later valid allocation does not adopt it.
	if v := recovered.inspect(interruptedStage); !strings.Contains(v.Reason, "unpublished") {
		t.Fatalf("interrupted allocation not diagnosable: %+v", v)
	}
	present(t, filepath.Join(interrupted, scratchMark))
	present(t, filepath.Join(unknown, "keep"))
}

func TestScratchConcurrentFirstUseAndDiscovery(t *testing.T) {
	now := time.Now()
	o := fixturePolicy(t)
	o.apply = true
	const count = 16
	start, stop, observerReady := make(chan struct{}), make(chan struct{}), make(chan struct{})
	errs := make(chan error, count+1)
	var allocators sync.WaitGroup
	var observer sync.WaitGroup
	observer.Add(1)
	go func() {
		defer observer.Done()
		close(observerReady)
		for {
			select {
			case <-stop:
				return
			default:
			}
			s, err := openScratchStore(o.workspace, false, nil)
			if err == nil {
				list, listErr := s.list("", "")
				s.root.Close()
				if listErr != nil {
					errs <- listErr
					return
				}
				for _, v := range list {
					if validScratchID(v.ID) && (v.Record == nil || v.State != "open") {
						errs <- fmt.Errorf("incomplete published resource: %+v", v)
						return
					}
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				errs <- fmt.Errorf("incomplete published store: %w", err)
				return
			}
			var discoveryErr error
			maintainScratch(now, nil, o, func(item cleanupItem, err error) {
				if err != nil || (validScratchID(item.ResourceID) && item.Status != "retained") ||
					(item.ResourceID == "" && item.Status == "skipped") {
					discoveryErr = fmt.Errorf("discovery encountered incomplete publication: %+v %v", item, err)
				}
			})
			if discoveryErr != nil {
				errs <- discoveryErr
				return
			}
		}
	}()
	<-observerReady
	for i := 0; i < count; i++ {
		allocators.Add(1)
		go func(i int) {
			defer allocators.Done()
			<-start
			s, err := openScratchStore(o.workspace, true, nil)
			if err != nil {
				errs <- err
				return
			}
			defer s.root.Close()
			_, err = s.create("first-use", fmt.Sprint(i), 0, false, now)
			errs <- err
		}(i)
	}
	close(start)
	allocators.Wait()
	close(stop)
	observer.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	s, err := openScratchStore(o.workspace, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.root.Close()
	all, err := s.list("", "")
	if err != nil || len(all) != count {
		t.Fatalf("incomplete allocations left by cooperating operations: %d %+v %v", len(all), all, err)
	}
	for _, v := range all {
		if v.State != "open" || v.Record == nil || v.Record.Project != "first-use" {
			t.Fatalf("invalid allocation: %+v", v)
		}
		present(t, v.Path)
	}
	entries, err := os.ReadDir(o.workspace)
	if err != nil || len(entries) != 1 || entries[0].Name() != scratchRootName {
		t.Fatalf("first-use stages left behind: %+v %v", entries, err)
	}
}

func TestScratchInterruptedRootInitialization(t *testing.T) {
	o := fixturePolicy(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	t.Setenv("GOCACHE", filepath.Join(home, "go-cache"))
	stage := filepath.Join(o.workspace, scratchRootStagePrefix+scratchToken())
	fixtureWrite(t, filepath.Join(stage, scratchRootMark), []byte("{"))
	s, err := openScratchStore(o.workspace, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.root.Close()
	// Exercise an actual no-replace losing root publish, even if scheduling
	// in the concurrent first-use test happened to initialize serially.
	ws, err := os.OpenRoot(o.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if err := initializeScratchRoot(ws); err != nil {
		t.Fatal(err)
	}
	if err := s.checkRoot(); err != nil {
		t.Fatalf("existing store replaced: %v", err)
	}
	o.apply = true
	report, err := maintain(time.Now(), home, o, idle)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, item := range report.Items {
		if item.Path == stage && item.Status == "skipped" && strings.Contains(item.Reason, "unpublished scratch store") {
			found = true
		}
	}
	if !found {
		t.Fatalf("interrupted root stage not reported: %+v", report)
	}
	present(t, filepath.Join(stage, scratchRootMark))
	entries, err := os.ReadDir(o.workspace)
	if err != nil || len(entries) != 2 {
		t.Fatalf("unexpected stage leftovers: %+v %v", entries, err)
	}
}

func TestScratchPressureOnlyCommittedRetirement(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	o.apply = true
	// No pressure. An untouched resource remains protected, but a durable
	// retirement decision, including undetached intent, can finish safely.
	o.maxUsed, o.minFree = 100, 0
	for _, detached := range []bool{false, true} {
		v := newScratch(t, s, now, 0, true)
		fixtureWrite(t, filepath.Join(v.Path, "artifact"), []byte("disposable"))
		scratchChange(t, s, v.ID, "release", now)
		if got := scratchClean(t, s, v.ID, now, o); got.Reason != "no filesystem pressure" {
			t.Fatalf("untouched: %+v", got)
		}
		// Model an interruption after committing retirement under pressure.
		if err := s.withEntry(v.ID, syscall.LOCK_EX, func(entry *os.Root, _ *os.File, r scratchRecord, name string) error {
			r.Retiring = true
			if err := writeScratchMeta(entry, scratchMark, r); err != nil {
				return err
			}
			if detached {
				return entry.Rename(name, scratchRetiring)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		scratchChange(t, s, v.ID, "pin", now)
		if got := scratchClean(t, s, v.ID, now, o); got.Reason != "pinned" {
			t.Fatalf("committed pin: %+v", got)
		}
		scratchChange(t, s, v.ID, "unpin", now)
		if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
			t.Fatalf("committed retirement after pressure relieved: %+v", got)
		}
		absent(t, filepath.Dir(v.Path))
	}
}

func TestScratchConcurrentAllocationAndLease(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	entry, err := openScratchDir(s.root, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer entry.Close()
	lease, err := scratchLease(entry, syscall.LOCK_SH)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	if _, err := s.change(v.ID, "release", now, nil, nil); err == nil || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("active lease accepted release: %v", err)
	}
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); !strings.Contains(got.Reason, "lease") {
		t.Fatalf("active: %+v", got)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < cap(errs); i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			other, err := openScratchStore(o.workspace, true, nil)
			if err != nil {
				errs <- err
				return
			}
			defer other.root.Close()
			a, err := other.create("independent", fmt.Sprint(i), 0, false, now)
			if err == nil {
				_, err = other.change(a.ID, "release", now, nil, nil)
			}
			if err == nil {
				got, cleanErr := cleanScratch(now, other, a.ID, nil, o)
				if cleanErr != nil || got.Status != "cleaned" {
					err = fmt.Errorf("independent cleanup: %+v %v", got, cleanErr)
				}
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	present(t, v.Path)
}

func TestScratchInterruptedRetirement(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	o.apply = true
	for _, missing := range []bool{false, true} {
		v := newScratch(t, s, now, 0, false)
		fixtureWrite(t, filepath.Join(v.Path, "remaining"), []byte("artifact"))
		if !missing {
			locked := filepath.Join(v.Path, "read-only")
			fixtureWrite(t, filepath.Join(locked, "remaining"), []byte("artifact"))
			if err := os.Chmod(locked, 0555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = os.Chmod(locked, 0755)
				_ = os.Chmod(filepath.Join(filepath.Dir(v.Path), scratchRetiring, "read-only"), 0755)
			})
		}
		scratchChange(t, s, v.ID, "release", now)
		err := s.withEntry(v.ID, syscall.LOCK_EX, func(entry *os.Root, _ *os.File, r scratchRecord, name string) error {
			r.Retiring = true
			if err := writeScratchMeta(entry, scratchMark, r); err != nil {
				return err
			}
			if err := entry.Rename(name, scratchRetiring); err != nil {
				return err
			}
			if missing {
				return entry.RemoveAll(scratchRetiring)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		recovered, err := openScratchStore(o.workspace, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		view := recovered.inspect(v.ID)
		if view.State != "retiring" {
			t.Fatalf("recovery: %+v", view)
		}
		if _, err := recovered.change(v.ID, "resume", now, nil, nil); err == nil {
			t.Fatal("partial deletion resumed as intact work")
		}
		scratchChange(t, recovered, v.ID, "pin", now)
		if got := scratchClean(t, recovered, v.ID, now, o); got.Reason != "pinned" {
			t.Fatalf("partial pin: %+v", got)
		}
		scratchChange(t, recovered, v.ID, "unpin", now)
		if got := scratchClean(t, recovered, v.ID, now, o); got.Status != "cleaned" || (missing && got.Removed != 0) {
			t.Fatalf("partial recovery: %+v", got)
		}
		recovered.root.Close()
		absent(t, filepath.Dir(v.Path))
	}
}

// Run the actual foreground wrapper in a separate process, then kill only
// that wrapper. Its still-running shell inherits the directory lease.
func TestScratchLeaseHelper(t *testing.T) {
	if os.Getenv("ASA_SCRATCH_LEASE_HELPER") != "1" {
		return
	}
	s, err := openScratchStore(os.Getenv("ASA_SCRATCH_WORKSPACE"), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.root.Close()
	code, err := s.run(os.Getenv("ASA_SCRATCH_ID"), []string{"sh", "-c", `touch "$1"; while [ ! -e "$2" ]; do sleep 0.02; done`, "fixture", os.Getenv("ASA_SCRATCH_READY"), os.Getenv("ASA_SCRATCH_STOP")}, false, nil, os.Stdout, os.Stderr)
	if err != nil || code != 0 {
		t.Fatalf("helper run: %d %v", code, err)
	}
}

func TestScratchLeaseSurvivesWrapperDeath(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	v := newScratch(t, s, now, 0, false)
	ready, stop := filepath.Join(o.workspace, "ready"), filepath.Join(o.workspace, "stop")
	cmd := exec.Command(os.Args[0], "-test.run=^TestScratchLeaseHelper$")
	cmd.Env = append(os.Environ(), "ASA_SCRATCH_LEASE_HELPER=1", "ASA_SCRATCH_WORKSPACE="+o.workspace, "ASA_SCRATCH_ID="+v.ID, "ASA_SCRATCH_READY="+ready, "ASA_SCRATCH_STOP="+stop)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() }()
	waitFor := func(f func() bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if f() {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("lease fixture timed out")
	}
	waitFor(func() bool { _, err := os.Stat(ready); return err == nil })
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if got := s.inspect(v.ID); !got.Busy {
		t.Fatalf("child lost lease: %+v", got)
	}
	if _, err := s.change(v.ID, "release", now, nil, nil); err == nil {
		t.Fatal("released while inherited lease active")
	}
	fixtureWrite(t, stop, nil)
	waitFor(func() bool { return !s.inspect(v.ID).Busy })
	scratchChange(t, s, v.ID, "release", now)
	o.apply = true
	if got := scratchClean(t, s, v.ID, now, o); got.Status != "cleaned" {
		t.Fatalf("cleanup after child exits: %+v", got)
	}
}

func TestScratchIntegratedMaintenance(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	active := newScratch(t, s, now, 0, false)
	released := newScratch(t, s, now, 0, false)
	fixtureWrite(t, filepath.Join(released.Path, "artifact"), []byte("delete"))
	ordinary := filepath.Join(o.workspace, "ordinary", "artifact")
	fixtureWrite(t, ordinary, []byte("keep"))
	shared := filepath.Join(active.Path, "go-build")
	t.Setenv("GOCACHE", shared)
	fixtureWrite(t, filepath.Join(shared, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"))
	hashed := filepath.Join(shared, "aa", "aa"+strings.Repeat("3", 62)+"-d")
	fixtureWrite(t, hashed, bytes.Repeat([]byte{1}, 4096))
	ageFixture(t, shared, now.Add(-10*24*time.Hour))
	scratchChange(t, s, released.ID, "release", now)
	o.apply = false
	report, err := maintain(now, home, o, idle)
	if err != nil {
		t.Fatal(err)
	}
	find := func(r maintenanceReport, id string) cleanupItem {
		for _, item := range r.Items {
			if item.ResourceID == id {
				return item
			}
		}
		t.Fatalf("missing report for %s", id)
		return cleanupItem{}
	}
	if got := find(report, released.ID); got.Status != "eligible" {
		t.Fatalf("preview: %+v", got)
	}
	present(t, released.Path)
	o.apply = true
	report, err = maintain(now, home, o, idle)
	if err != nil {
		t.Fatal(err)
	}
	if got := find(report, released.ID); got.Status != "cleaned" {
		t.Fatalf("apply: %+v", got)
	}
	if got := find(report, active.ID); got.Status != "retained" {
		t.Fatalf("active: %+v", got)
	}
	absent(t, filepath.Dir(released.Path))
	present(t, hashed)
	present(t, ordinary)
	if report.WorkspaceBefore.TotalBytes == 0 || report.WorkspaceAfter.TotalBytes == 0 {
		t.Fatal("missing filesystem measurements")
	}
}

func TestScratchCLIReadOnlyAndOptions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("CLI deliberately requires unprivileged worker")
	}
	workspace := t.TempDir()
	var out, stderr bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		stderr.Reset()
		return RunScratch(args, &out, &stderr)
	}
	if code := run("list", "--workspace", workspace); code != 0 || strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("empty list: %d %s %s", code, out.String(), stderr.String())
	}
	absent(t, filepath.Join(workspace, scratchRootName))
	if code := run("create", "--workspace", workspace, "--project", "fixture", "--retain", "5m", "--pressure-only"); code != 0 {
		t.Fatalf("create: %d %s", code, stderr.String())
	}
	var v scratchView
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if code := run("release", "--workspace", workspace, "--id", v.ID); code != 0 {
		t.Fatalf("release: %s", stderr.String())
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v.Record.Retain != 5*time.Minute || !v.Record.PressureOnly {
		t.Fatalf("first release reset stored policy: %+v %v", v, err)
	}
	if v.Record.Released == nil {
		t.Fatal("first release did not establish the retention timestamp")
	}
	firstRelease := *v.Record.Released
	if code := run("release", "--workspace", workspace, "--id", v.ID, "--retain=0s", "--pressure-only"); code != 0 {
		t.Fatalf("release options: %s", stderr.String())
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v.Record.Retain != 0 || !v.Record.PressureOnly || v.Record.Released == nil || !v.Record.Released.Equal(firstRelease) {
		t.Fatalf("release options changed original timestamp: %+v %v", v, err)
	}
	if code := run("release", "--workspace", workspace, "--id", v.ID); code != 0 {
		t.Fatalf("repeated release: %s", stderr.String())
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v.Record.Retain != 0 || !v.Record.PressureOnly || v.Record.Released == nil || !v.Record.Released.Equal(firstRelease) {
		t.Fatalf("omitted release options or repeated release reset policy/time: %+v %v", v, err)
	}
	if code := run("release", "--workspace", workspace, "--id", v.ID, "--pressure-only=false"); code != 0 {
		t.Fatalf("explicit pressure policy override: %s", stderr.String())
	}
	if err := json.Unmarshal(out.Bytes(), &v); err != nil || v.Record.Retain != 0 || v.Record.PressureOnly || v.Record.Released == nil || !v.Record.Released.Equal(firstRelease) {
		t.Fatalf("explicit false changed unrelated release policy/time: %+v %v", v, err)
	}
}

func TestScratchHelpIsReadOnlyAndActionable(t *testing.T) {
	workspace := t.TempDir()
	for _, arg := range []string{"--help", "-h", "help"} {
		var out, stderr bytes.Buffer
		if code := RunScratch([]string{arg}, &out, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("scratch %s: exit=%d stderr=%q", arg, code, stderr.String())
		}
		for _, cue := range []string{
			"Ordinary", "agent_environment.workspace_dir", "create --workspace",
			"list --workspace", "status|resume|pin|unpin", "run --workspace",
			"-- COMMAND", "release --workspace", "AI_SERVER_AGENT_SCRATCH",
			"reconcile the ID before creating again", "state, busy and reason",
			"Release only after all consumers finish", "disconnect or elapsed time is not completion",
			"Copy required evidence out or pin it", "Creation defaults: retention " + scratchDefaultRetain.String(),
			"pressure-only off", "First release starts retention", "Omitted release flags preserve stored settings",
			"Repeated release keeps the original release timestamp", "Zero or elapsed retention",
			"before detachment", "cache maintenance --workspace PATH",
			"--scratch-id ID", "--apply to retire only that resource", "--apply acts on ALL eligible targets", "Do not adopt old folders",
		} {
			if !strings.Contains(out.String(), cue) {
				t.Errorf("scratch help missing decision or invocation cue %q", cue)
			}
		}
	}
	for _, action := range []string{"create", "list", "status", "run", "release", "resume", "pin", "unpin"} {
		var out, stderr bytes.Buffer
		if code := RunScratch([]string{action, "--help"}, &out, &stderr); code != 0 || stderr.Len() != 0 || !strings.Contains(out.String(), "-workspace") {
			t.Fatalf("scratch %s --help: exit=%d stdout=%q stderr=%q", action, code, out.String(), stderr.String())
		}
		switch action {
		case "create":
			if !strings.Contains(out.String(), "(default "+scratchDefaultRetain.String()+")") || !strings.Contains(out.String(), "off unless enabled") {
				t.Errorf("create help omits actual initial policy: %s", out.String())
			}
		case "release":
			for _, cue := range []string{"First release starts retention", "Omitted release flags preserve stored settings", "Repeated release keeps the original release timestamp", "Zero or elapsed retention", "override stored retention (omit to preserve", "override stored pressure-only policy (omit to preserve", "use =false to disable"} {
				if !strings.Contains(out.String(), cue) {
					t.Errorf("release help missing %q: %s", cue, out.String())
				}
			}
			if strings.Contains(out.String(), "(default") || strings.Contains(out.String(), scratchDefaultRetain.String()) {
				t.Errorf("release help invents a default rather than preserving stored settings: %s", out.String())
			}
		}
	}
	var out, stderr bytes.Buffer
	if code := RunScratch([]string{"create", "--workspace", workspace, "--help"}, &out, &stderr); code != 0 {
		t.Fatalf("help with workspace: exit=%d stderr=%q", code, stderr.String())
	}
	absent(t, filepath.Join(workspace, scratchRootName))
}

func TestTargetedScratchMaintenance(t *testing.T) {
	now := time.Now()
	s, o := scratchFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	target := newScratch(t, s, now, 0, false)
	peer := newScratch(t, s, now, 0, false)
	open := newScratch(t, s, now, 0, false)
	pinned := newScratch(t, s, now, 0, false)
	for _, v := range []scratchView{target, peer, open, pinned} {
		fixtureWrite(t, filepath.Join(v.Path, "artifact"), []byte("fixture"))
	}
	for _, v := range []scratchView{target, peer, pinned} {
		scratchChange(t, s, v.ID, "release", now)
	}
	scratchChange(t, s, pinned.ID, "pin", now)
	ordinary := filepath.Join(o.workspace, "ordinary", "keep")
	fixtureWrite(t, ordinary, []byte("ordinary"))
	// A separately eligible native cache must not even be visited.
	shared := filepath.Join(home, "go-build")
	t.Setenv("GOCACHE", shared)
	fixtureWrite(t, filepath.Join(shared, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"))
	hashed := filepath.Join(shared, "aa", "aa"+strings.Repeat("3", 62)+"-d")
	fixtureWrite(t, hashed, bytes.Repeat([]byte{1}, 2<<20))
	ageFixture(t, shared, now.Add(-10*24*time.Hour))
	check := func(id, want string, apply bool) {
		t.Helper()
		o.scratchID, o.apply = id, apply
		r, err := maintain(now, home, o, idle)
		if err != nil || r.ScratchID != id || r.Managed != nil || len(r.Items) != 1 || r.Items[0].ResourceID != id || r.Items[0].Status != want {
			t.Fatalf("target %s: %+v %v", id, r, err)
		}
	}
	check(target.ID, "eligible", false)
	present(t, target.Path)
	check(open.ID, "retained", true)
	check(pinned.ID, "retained", true)
	check(target.ID, "cleaned", true)
	absent(t, filepath.Dir(target.Path))
	check(target.ID, "skipped", true)
	for _, path := range []string{peer.Path, open.Path, pinned.Path, ordinary, hashed} {
		present(t, path)
	}
	for _, selector := range []string{"", "wrong", "../escape"} {
		if _, err := maintenanceFlags([]string{"--scratch-id=" + selector, "--apply"}, &bytes.Buffer{}); err == nil {
			t.Fatalf("invalid selector %q could fall back to global apply", selector)
		}
	}
	if parsed, err := maintenanceFlags([]string{"--scratch-id=" + peer.ID}, &bytes.Buffer{}); err != nil || parsed.scratchID != peer.ID || parsed.apply {
		t.Fatalf("targeted preview flags: %+v %v", parsed, err)
	}
	o.workspace = t.TempDir()
	check(target.ID, "skipped", true)
	absent(t, filepath.Join(o.workspace, scratchRootName))
}
