package cachemaintenance

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func idle(...string) (bool, error)     { return false, nil }
func occupied(...string) (bool, error) { return true, nil }

func fixtureWrite(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
func ageFixture(t *testing.T, path string, stamp time.Time) {
	t.Helper()
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return os.Chtimes(p, stamp, stamp)
	})
	if err != nil {
		t.Fatal(err)
	}
}
func present(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %s: %v", path, err)
	}
}
func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected absent %s: %v", path, err)
	}
}
func fixturePolicy(t *testing.T) maintenanceOptions {
	t.Helper()
	o, err := maintenanceFlags(nil, os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	o.workspace = t.TempDir()
	o.maxUsed = 100
	o.minFree = 0
	o.goBudget = 1
	return o
}

func TestSharedGoMaintenanceOldEntriesOnly(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	cache := filepath.Join(home, "go-build")
	fixtureWrite(t, filepath.Join(cache, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"))
	old := filepath.Join(cache, "aa", "aa"+strings.Repeat("1", 62)+"-d")
	recent := filepath.Join(cache, "bb", "bb"+strings.Repeat("2", 62)+"-d")
	unknown := filepath.Join(cache, "aa", "unrelated-evidence")
	marker := filepath.Join(cache, "fuzz", "keep")
	fixtureWrite(t, old, bytes.Repeat([]byte{3}, 2<<20))
	fixtureWrite(t, recent, bytes.Repeat([]byte{4}, 2<<20))
	fixtureWrite(t, unknown, []byte("preserve"))
	fixtureWrite(t, marker, []byte("preserve"))
	ageFixture(t, old, now.Add(-96*time.Hour))
	o := fixturePolicy(t)
	r, err := cleanSharedGo(now, cache, home, nil, o, idle)
	if err != nil || r.Status != "eligible" || r.Planned < 2<<20 || r.Removed != 0 {
		t.Fatalf("preview: %+v %v", r, err)
	}
	present(t, old)
	o.apply = true
	r, err = cleanSharedGo(now, cache, home, nil, o, occupied)
	if err != nil || r.Removed != 0 || !strings.Contains(r.Reason, "active") {
		t.Fatalf("busy: %+v %v", r, err)
	}
	present(t, old)
	r, err = cleanSharedGo(now, cache, home, nil, o, idle)
	if err != nil || r.Status != "cleaned" || r.Removed < 2<<20 {
		t.Fatalf("apply: %+v %v", r, err)
	}
	absent(t, old)
	for _, p := range []string{recent, unknown, marker, filepath.Join(cache, "README")} {
		present(t, p)
	}
	r, err = cleanSharedGo(now, cache, home, nil, o, idle)
	if err != nil || r.Removed != 0 {
		t.Fatalf("repeat: %+v %v", r, err)
	}
}
func TestSharedGoMaintenanceRechecksAgeAndLayout(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	cache := filepath.Join(home, "go")
	fixtureWrite(t, filepath.Join(cache, "README"), []byte("not a Go cache"))
	old := filepath.Join(cache, "aa", "aa"+strings.Repeat("3", 62)+"-d")
	fixtureWrite(t, old, bytes.Repeat([]byte{1}, 2<<20))
	ageFixture(t, old, now.Add(-96*time.Hour))
	o := fixturePolicy(t)
	o.apply = true
	r, err := cleanSharedGo(now, cache, home, nil, o, idle)
	if err != nil || r.Removed != 0 || r.Status != "skipped" {
		t.Fatalf("invalid marker: %+v %v", r, err)
	}
	fixtureWrite(t, filepath.Join(cache, "README"), []byte("This directory holds cached build artifacts from the Go build system.\n"))
	changed := false
	r, err = cleanSharedGo(now, cache, home, nil, o, func(...string) (bool, error) {
		if !changed {
			changed = true
			return false, os.Chtimes(old, now, now)
		}
		return false, nil
	})
	if err != nil || r.Removed != 0 {
		t.Fatalf("freshened: %+v %v", r, err)
	}
	present(t, old)
	if err := os.Symlink(cache, filepath.Join(home, "alias")); err != nil {
		t.Fatal(err)
	}
	r, err = cleanSharedGo(now, filepath.Join(home, "alias"), home, nil, o, idle)
	if err != nil || r.Status != "skipped" {
		t.Fatalf("symlink: %+v %v", r, err)
	}
}

func rustFixture(t *testing.T, now time.Time) (string, string, string) {
	t.Helper()
	repo := t.TempDir()
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	fixtureWrite(t, filepath.Join(repo, ".gitignore"), []byte("/target/\n"))
	fixtureWrite(t, filepath.Join(repo, "Cargo.toml"), []byte("[package]\nname='fixture'\nversion='0.1.0'\n"))
	target := filepath.Join(repo, "target")
	profile := filepath.Join(target, "debug")
	fixtureWrite(t, filepath.Join(target, "CACHEDIR.TAG"), []byte("Signature: 8a477f597d28d172789f06886806bc55\n# This file is a cache directory tag created by cargo.\n"))
	lock := filepath.Join(profile, ".cargo-lock")
	fixtureWrite(t, lock, nil)
	for _, name := range []string{"deps", "incremental", "build", ".fingerprint"} {
		fixtureWrite(t, filepath.Join(profile, name, "artifact"), bytes.Repeat([]byte{1}, 4096))
	}
	fixtureWrite(t, filepath.Join(profile, "final-binary"), []byte("keep"))
	fixtureWrite(t, filepath.Join(target, "release", "artifact"), []byte("keep"))
	fixtureWrite(t, filepath.Join(target, "transactional-db-validation", "script.sh"), []byte("keep"))
	ageFixture(t, target, now.Add(-10*24*time.Hour))
	return repo, target, lock
}
func TestRustMaintenanceNativeLockAndEvidence(t *testing.T) {
	now := time.Now()
	_, target, lock := rustFixture(t, now)
	o := fixturePolicy(t)
	r, err := cleanRust(now, target, nil, o, idle)
	if err != nil || r.Status != "eligible" || r.Planned == 0 || r.Removed != 0 {
		t.Fatalf("preview: %+v %v", r, err)
	}
	li, err := os.Stat(lock)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	o.apply = true
	r, err = cleanRust(now, target, nil, o, idle)
	if err != nil || r.Removed != 0 || !strings.Contains(r.Reason, "locked") {
		t.Fatalf("native lock: %+v %v", r, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	r, err = cleanRust(now, target, nil, o, idle)
	if err != nil || r.Status != "cleaned" || r.Removed == 0 {
		t.Fatalf("cleanup: %+v %v", r, err)
	}
	for _, name := range []string{"deps", "incremental", "build", ".fingerprint"} {
		absent(t, filepath.Join(target, "debug", name))
	}
	current, err := os.Stat(lock)
	if err != nil || !os.SameFile(li, current) {
		t.Fatal("Cargo lock inode changed")
	}
	for _, p := range []string{"debug/final-binary", "release/artifact", "transactional-db-validation/script.sh", "CACHEDIR.TAG"} {
		present(t, filepath.Join(target, p))
	}
}
func TestRustMaintenanceSkipsTrackedRecentAndMounted(t *testing.T) {
	now := time.Now()
	repo, target, _ := rustFixture(t, now)
	o := fixturePolicy(t)
	o.apply = true
	artifact := filepath.Join(target, "debug", "deps", "artifact")
	for _, mount := range []string{target, filepath.Join(target, "debug"), filepath.Join(target, "debug", "deps")} {
		r, err := cleanRust(now, target, []string{mount}, o, idle)
		if err != nil || r.Status != "skipped" || !strings.Contains(r.Reason, "mount") {
			t.Fatalf("mount %q: %+v %v", mount, r, err)
		}
		present(t, artifact)
	}
	var r cleanupItem
	var err error
	if err := os.Chtimes(artifact, now, now); err != nil {
		t.Fatal(err)
	}
	r, err = cleanRust(now, target, nil, o, idle)
	if err != nil || r.Status != "retained" {
		t.Fatalf("recent: %+v %v", r, err)
	}
	ageFixture(t, target, now.Add(-10*24*time.Hour))
	if out, err := exec.Command("git", "-C", repo, "add", "-f", "target/debug/deps/artifact").CombinedOutput(); err != nil {
		t.Fatalf("git: %v %s", err, out)
	}
	r, err = cleanRust(now, target, nil, o, idle)
	if err != nil || r.Status != "skipped" || !strings.Contains(r.Reason, "untracked") {
		t.Fatalf("tracked: %+v %v", r, err)
	}
	present(t, artifact)
}
func TestToolCacheMaintenancePressureAndPreservation(t *testing.T) {
	now := time.Now()
	home := t.TempDir()
	cache := filepath.Join(home, ".npm", "_cacache")
	fixtureWrite(t, filepath.Join(cache, "download"), []byte("cache"))
	keep := filepath.Join(home, ".npmrc")
	fixtureWrite(t, keep, []byte("keep"))
	ageFixture(t, cache, now.Add(-10*24*time.Hour))
	o := fixturePolicy(t)
	o.apply = true
	r, err := cleanStaleTree(now, cache, []string{"npm"}, nil, o, idle)
	if err != nil || r.Status != "retained" {
		t.Fatalf("no pressure: %+v %v", r, err)
	}
	o.minFree = 1 << 30
	r, err = cleanStaleTree(now, cache, []string{"npm"}, nil, o, occupied)
	if err != nil || r.Status != "skipped" {
		t.Fatalf("active: %+v %v", r, err)
	}
	o.apply = false
	r, err = cleanStaleTree(now, cache, []string{"npm"}, nil, o, idle)
	if err != nil || r.Status != "eligible" || r.Removed != 0 {
		t.Fatalf("preview: %+v %v", r, err)
	}
	present(t, cache)
	o.apply = true
	r, err = cleanStaleTree(now, cache, []string{"npm"}, nil, o, idle)
	if err != nil || r.Status != "cleaned" {
		t.Fatalf("apply: %+v %v", r, err)
	}
	absent(t, cache)
	present(t, keep)
}
func TestMaintenanceLeaseDoesNotOverlap(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	f, err := maintenanceLease()
	if err != nil {
		t.Fatal(err)
	}
	defer release(f)
	if second, err := maintenanceLease(); err == nil {
		release(second)
		t.Fatal("parallel apply admitted")
	}
}
func TestMaintenancePolicyValidation(t *testing.T) {
	for _, args := range [][]string{{"--older-days=0"}, {"--go-older-hours=-1"}, {"--max-used-percent=101"}, {"--min-free-mib=-1"}, {"--unknown=1"}} {
		if _, err := maintenanceFlags(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("invalid args accepted: %v", args)
		}
	}
	if _, err := maintenanceFlags([]string{"--go-cache-mib=0", "--min-free-mib=0", "--max-used-percent=100"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

// Exercise actual native cache formats and regeneration without touching any
// installed worker cache. This opt-in test needs locally installed toolchains.
func TestMaintenanceNativeRebuild(t *testing.T) {
	if os.Getenv("ASA_NATIVE_MAINTENANCE_TEST") != "1" {
		t.Skip("set ASA_NATIVE_MAINTENANCE_TEST=1 to exercise installed toolchains")
	}
	now := time.Now()
	run := func(dir string, env []string, tool string, args ...string) {
		t.Helper()
		cmd := exec.Command(tool, args...)
		cmd.Dir, cmd.Env = dir, append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", tool, args, err, out)
		}
	}
	t.Run("Go", func(t *testing.T) {
		dir := t.TempDir()
		cache := filepath.Join(dir, "go-build")
		fixtureWrite(t, filepath.Join(dir, "go.mod"), []byte("module example.test/fixture\n\ngo 1.26\n"))
		fixtureWrite(t, filepath.Join(dir, "fixture.go"), []byte("package fixture\nfunc Answer() int { return 42 }\n"))
		env := []string{"GOCACHE=" + cache, "GOTOOLCHAIN=local", "GOPROXY=off", "GOENV=off", "GOWORK=off"}
		run(dir, env, "go", "build", "./...")
		ageFixture(t, cache, now.Add(-96*time.Hour))
		o := fixturePolicy(t)
		o.minFree = 1 << 30 // fixture-only pressure
		o.apply = true
		r, err := cleanSharedGo(now, cache, dir, nil, o, idle)
		if err != nil || r.Removed == 0 {
			t.Fatalf("native Go cleanup: %+v %v", r, err)
		}
		run(dir, env, "go", "build", "./...")
	})
	t.Run("Cargo", func(t *testing.T) {
		dir := t.TempDir()
		target := filepath.Join(dir, "target")
		run(dir, nil, "git", "init", "-q")
		fixtureWrite(t, filepath.Join(dir, ".gitignore"), []byte("/target/\n"))
		fixtureWrite(t, filepath.Join(dir, "Cargo.toml"), []byte("[package]\nname='maintenance_fixture'\nversion='0.1.0'\nedition='2021'\n"))
		fixtureWrite(t, filepath.Join(dir, "src", "main.rs"), []byte("fn main() { println!(\"ok\"); }\n"))
		env := []string{"CARGO_TARGET_DIR=" + target, "CARGO_NET_OFFLINE=true"}
		run(dir, env, "cargo", "build", "--offline", "-q")
		keep := filepath.Join(target, "custom-validation", "result")
		fixtureWrite(t, keep, []byte("preserve"))
		ageFixture(t, target, now.Add(-10*24*time.Hour))
		o := fixturePolicy(t)
		o.apply = true
		r, err := cleanRust(now, target, nil, o, idle)
		if err != nil || r.Removed == 0 {
			t.Fatalf("native Cargo cleanup: %+v %v", r, err)
		}
		present(t, keep)
		present(t, filepath.Join(target, "debug", "maintenance_fixture"))
		run(dir, env, "cargo", "build", "--offline", "-q")
		run(dir, nil, filepath.Join(target, "debug", "maintenance_fixture"))
	})
}
