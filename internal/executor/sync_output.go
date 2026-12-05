package executor

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

var errSyncOutputLimit = errors.New("synchronous output exceeds configured retention limit")

const syncSpoolMarkerSuffix = ".sync-spool"

// syncOutputCapture keeps the bounded in-response preview and preserves the
// exact output stream for existing job_output offset reads. A private marker
// holds an exclusive flock for the lifetime of each in-flight transcript:
// after an Executor crash the marker survives but its lock does not.
// A structured program keeps stdout and stderr distinct, but uses the same
// aggregate per-command retention budget as the existing merged Bash stream.
type syncOutputBudget struct {
	mu        sync.Mutex
	max, seen int64
}

func (b *syncOutputBudget) take(n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n > b.max-b.seen {
		return fmt.Errorf("%w: combined streams exceed %d bytes", errSyncOutputLimit, b.max)
	}
	b.seen += n
	return nil
}

type syncOutputCapture struct {
	mu                 sync.Mutex
	server             *Server
	budget             *syncOutputBudget
	forceSpool         bool
	artifact           bool // retained non-process report, not command exit evidence
	ctx                context.Context
	artifactRecordPath string
	preview            *boundedOutputCollector
	buffer             []byte
	file               *os.File
	marker             *os.File
	markerPath         string
	statusPath         string
	jobID              string
	seen               int64
	max                int64
	failure            error
}

func (s *Server) syncOutputSpoolBytes() int64 {
	return int64(s.cfg.EffectiveRuntime().SyncOutputSpoolMiB) << 20
}

func newSyncOutputCapture(s *Server) *syncOutputCapture {
	return &syncOutputCapture{
		server: s, preview: newBoundedOutputCollector(maxSyncOutputBytes),
		max: s.syncOutputSpoolBytes(),
	}
}

func (w *syncOutputCapture) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failure != nil {
		return 0, w.failure
	}
	if w.ctx != nil && w.ctx.Err() != nil {
		w.failure = w.ctx.Err()
		return 0, w.failure
	}
	if int64(len(p)) > w.max-w.seen {
		w.failure = fmt.Errorf("%w: maximum %d MiB (runtime.sync_output_spool_mib)", errSyncOutputLimit, w.max>>20)
		return 0, w.failure
	}
	if w.budget != nil {
		if err := w.budget.take(int64(len(p))); err != nil {
			w.failure = err
			return 0, err
		}
	}
	if w.file == nil && len(w.buffer)+len(p) > maxSyncOutputBytes {
		if err := w.spill(); err != nil {
			w.failure = fmt.Errorf("preserve command output: %w", err)
			return 0, w.failure
		}
	}
	if w.file == nil {
		w.buffer = append(w.buffer, p...)
	} else if err := writeComplete(w.file, p); err != nil {
		w.failure = fmt.Errorf("write retained command output: %w", err)
		return 0, w.failure
	}
	w.seen += int64(len(p))
	if !w.artifact {
		_, _ = w.preview.Write(p)
	}
	return len(p), nil
}

func writeComplete(f *os.File, p []byte) error {
	n, err := f.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}

// spill runs only while the capture mutex is held. The short admission mutex
// is shared with persistent-Job disk checks, not with command execution.
// An actual fallocate reservation consumes available filesystem blocks; the
// next concurrent admission sees the reduced free capacity. Thus the audit
// and persistent-Job reserve cannot be double-booked by concurrent spools.
func (s *Server) lockSyncSpool(ctx context.Context) error {
	if ctx.Done() == nil {
		s.syncSpoolMu.Lock()
		return nil
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.syncSpoolMu.TryLock() {
			if err := ctx.Err(); err != nil {
				s.syncSpoolMu.Unlock()
				return err
			}
			return nil
		}
		if s.syncSpoolWaitTestHook != nil {
			s.syncSpoolWaitTestHook()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func (w *syncOutputCapture) spill() error {
	ctx := w.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	jobsDir, claimsDir, err := w.server.ensureJobState()
	if err != nil {
		return err
	}
	if w.server.jobsMu.TryLock() {
		_ = w.server.cleanupCompletedJobArtifactsContext(ctx, jobsDir, claimsDir)
		w.server.jobsMu.Unlock()
	}
	if err := w.server.lockSyncSpool(ctx); err != nil {
		return err
	}
	defer w.server.syncSpoolMu.Unlock()

	growthReserve, _, err := w.server.jobStorageReserveContext(ctx, jobsDir)
	if err != nil {
		return fmt.Errorf("inspect output spool storage obligations: %w", err)
	}
	reserve := jobStorageAdd(growthReserve, w.max)
	if err := ctx.Err(); err != nil {
		return err
	}
	checkReserve := jobStateHasReserve
	if w.server.syncSpoolReserveCheckTestHook != nil {
		checkReserve = w.server.syncSpoolReserveCheckTestHook
	}
	if safe, free, err := checkReserve(jobsDir, reserve); err != nil {
		return fmt.Errorf("check output spool disk reserve for %q: %w", jobsDir, err)
	} else if !safe {
		return fmt.Errorf("output spool disk capacity is insufficient for %q: %d bytes available; %d-byte reserve required", jobsDir, free, reserve)
	}

	for n := 0; n < 3; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		nonce, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
		if err != nil {
			return err
		}
		id := nonce.String() // existing job_output IDs are decimal
		paths := jobPathsFor(jobsDir, id)
		markerPath := filepath.Join(jobsDir, id+syncSpoolMarkerSuffix)
		marker, err := os.OpenFile(markerPath, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		logCreated, statusCreated := false, false
		var f *os.File
		fail := func(cause error) error {
			if f != nil {
				cause = errors.Join(cause, f.Close())
			}
			if statusCreated {
				cause = errors.Join(cause, removeIfExists(paths.status))
			}
			if logCreated {
				cause = errors.Join(cause, removeIfExists(paths.log))
			}
			cause = errors.Join(cause, marker.Close(), removeIfExists(markerPath))
			return cause
		}
		if err := syscall.Flock(int(marker.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return fail(err)
		}
		if err := createJobFile(paths.log, uint32(os.Geteuid()), uint32(os.Getegid())); err != nil {
			if errors.Is(err, os.ErrExist) {
				_ = fail(nil)
				continue
			}
			return fail(err)
		}
		logCreated = true
		if err := createJobFile(paths.status, uint32(os.Geteuid()), uint32(os.Getegid())); err != nil {
			if errors.Is(err, os.ErrExist) {
				_ = fail(nil)
				continue
			}
			return fail(err)
		}
		statusCreated = true
		f, err = os.OpenFile(paths.log, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
		if err != nil {
			return fail(err)
		}
		// FALLOC_FL_KEEP_SIZE would leave invisible reserved extents after
		// completion. Ordinary fallocate plus Truncate(actual bytes) releases
		// all unused blocks, including on cancellation and error cleanup.
		if err := unix.Fallocate(int(f.Fd()), 0, 0, w.max); err != nil {
			return fail(fmt.Errorf("reserve %d bytes of transcript space: %w", w.max, err))
		}
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if err := writeComplete(f, w.buffer); err != nil {
			return fail(err)
		}
		w.file = f
		w.marker = marker
		w.markerPath = markerPath
		w.jobID = id
		w.statusPath = paths.status
		w.buffer = nil
		return nil
	}
	return errors.New("could not allocate unique output artifact")
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// abortSyncSpool never advertises partial output and returns the reserved
// blocks to the filesystem. The marker is removed while its lock is held.
func (w *syncOutputCapture) abortSyncSpool(cause error) error {
	if w.file != nil {
		cause = errors.Join(cause, w.file.Close())
		w.file = nil
	}
	if w.artifactRecordPath != "" {
		cause = errors.Join(cause, removeIfExists(w.artifactRecordPath))
	}
	if w.statusPath != "" {
		cause = errors.Join(cause, removeIfExists(w.statusPath))
		cause = errors.Join(cause, removeIfExists(strings.TrimSuffix(w.statusPath, ".status")+".log"))
	}
	if w.markerPath != "" {
		cause = errors.Join(cause, removeIfExists(w.markerPath))
	}
	if w.marker != nil {
		cause = errors.Join(cause, w.marker.Close())
		w.marker = nil
	}
	return cause
}

// Finish is called after the process has exited or has been stopped. Only
// after truncate/fsync/close and durable terminal evidence (real exit code
// or non-process artifact record) may it advertise the job_output recovery ID.
func (w *syncOutputCapture) Finish(resp *Response, maxTextFallbackBytes int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failure == nil && w.ctx != nil {
		w.failure = w.ctx.Err()
	}
	if w.file == nil && w.failure == nil && len(w.buffer) > 0 {
		wire, err := json.Marshal(resp)
		if err != nil {
			w.failure = err
		} else if w.forceSpool || len(wire)+2048 > maxTextFallbackBytes || w.preview.Result().Truncated {
			w.failure = w.spill()
		}
	}
	if w.file == nil {
		return w.failure
	}
	if w.failure != nil {
		w.failure = w.abortSyncSpool(w.failure)
		return w.failure
	}
	if err := w.file.Truncate(w.seen); err != nil {
		w.failure = w.abortSyncSpool(err)
		return w.failure
	}
	if err := w.file.Sync(); err != nil {
		w.failure = w.abortSyncSpool(err)
		return w.failure
	}
	if err := w.file.Close(); err != nil {
		w.file = nil
		w.failure = w.abortSyncSpool(err)
		return w.failure
	}
	w.file = nil
	if w.ctx != nil && w.ctx.Err() != nil {
		w.failure = w.abortSyncSpool(w.ctx.Err())
		return w.failure
	}
	var statusErr error
	if w.artifact {
		// Keep the legacy primary status in its recognized unknown form.
		// A root-owned, versioned terminal extension proves data availability
		// without making older readers mistake this for a completed process.
		paths := jobPathsFor(filepath.Dir(w.statusPath), w.jobID)
		statusErr = createJobFile(paths.programStatus, uint32(os.Geteuid()), uint32(os.Getegid()))
		if statusErr == nil {
			w.artifactRecordPath = paths.programStatus
			statusErr = writeJobStatusText(paths.programStatus, jobArtifactRecord)
		}
		if statusErr == nil {
			statusErr = writeJobStatusText(w.statusPath, jobStatusUnknown)
		}
	} else {
		statusErr = writeJobStatus(w.statusPath, resp.ExitCode)
	}
	if statusErr != nil {
		w.failure = w.abortSyncSpool(statusErr)
		return w.failure
	}
	if err := removeIfExists(w.markerPath); err != nil {
		w.failure = w.abortSyncSpool(err)
		return w.failure
	}
	if err := w.marker.Close(); err != nil {
		w.marker = nil
		w.failure = errors.Join(w.failure, err)
		return w.failure
	}
	w.marker = nil
	resp.JobID = w.jobID
	return nil
}

// An abandoned synchronous spool may have a partially-written .status file.
// Read it using the same safe inode and shared status lock as persistent Jobs,
// but treat nonnumeric/torn content as incomplete instead of a startup error.
func (s *Server) syncSpoolHasCommittedStatus(path string) (bool, error) {
	f, err := s.openJobFile(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	if err := lockJobStatusFile(f, syscall.LOCK_SH); err != nil {
		return false, err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	raw, err := io.ReadAll(io.LimitReader(f, 65))
	if err != nil {
		return false, err
	}
	if len(raw) > 64 {
		return false, nil
	}
	// writeJobStatus emits exactly fmt.Fprintf("%d\n", exitCode).
	// A parseable numeric prefix (for example "13" from "137\n") is
	// not a completed record. Do not change persistent-Job status parsing;
	// only abandoned synchronous spools require this recovery proof.
	if len(raw) < 2 || raw[len(raw)-1] != '\n' {
		return false, nil
	}
	if string(raw) == jobStatusUnknown+"\n" {
		id := strings.TrimSuffix(filepath.Base(path), ".status")
		return s.hasRetainedArtifact(jobPathsFor(filepath.Dir(path), id), jobStatusUnknown)
	}
	exitCode, parseErr := strconv.Atoi(string(raw[:len(raw)-1]))
	return parseErr == nil && string(raw) == strconv.Itoa(exitCode)+"\n", nil
}

// cleanupInterruptedSyncSpools is safe both on Executor startup and during
// normal Job retention. It never retires an active capture: flock remains held
// for the entire lifetime of the owning process. Crash-left partial output is
// discarded; fully committed exit or artifact evidence retains its data.
func (s *Server) cleanupInterruptedSyncSpools(jobsDir string) error {
	return s.cleanupInterruptedSyncSpoolsContext(context.Background(), jobsDir)
}

func (s *Server) cleanupInterruptedSyncSpoolsContext(ctx context.Context, jobsDir string) error {
	if err := s.lockSyncSpool(ctx); err != nil {
		return err
	}
	defer s.syncSpoolMu.Unlock()
	entries, err := os.ReadDir(jobsDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), syncSpoolMarkerSuffix) {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), syncSpoolMarkerSuffix)
		if _, err := safeID(id); err != nil {
			continue
		}
		markerPath := filepath.Join(jobsDir, entry.Name())
		marker, err := s.openJobFile(markerPath)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := syscall.Flock(int(marker.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = marker.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				continue
			}
			return err
		}
		paths := jobPathsFor(jobsDir, id)
		// A crash during the status writer can leave a torn or oversized
		// status file. It is not complete proof; discard only under the
		// now-unlocked, root-private spool marker rather than preventing
		// Executor startup indefinitely.
		complete, err := s.syncSpoolHasCommittedStatus(paths.status)
		if err != nil {
			_ = marker.Close()
			return err
		}
		if complete {
			f, openErr := s.openJobFile(paths.log)
			if openErr == nil {
				_ = f.Close()
			} else if os.IsNotExist(openErr) {
				complete = false
			} else {
				_ = marker.Close()
				return openErr
			}
		}
		if !complete {
			if err := removeJobPaths(paths); err != nil {
				_ = marker.Close()
				return err
			}
		}
		if err := removeIfExists(markerPath); err != nil {
			_ = marker.Close()
			return err
		}
		if err := marker.Close(); err != nil {
			return err
		}
	}
	return nil
}
