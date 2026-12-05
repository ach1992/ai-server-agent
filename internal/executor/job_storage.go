package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ach1992/ai-server-agent/internal/config"
	"golang.org/x/sys/unix"
)

// Stream batches are an implementation detail, not a maximum retained history.
func visitJobClaims(ctx context.Context, dir string, visit func(string, jobClaim) error) error {
	return scanJobClaims(ctx, dir, func(path string, c jobClaim, err error) error {
		if err != nil {
			return err
		}
		return visit(path, c)
	})
}
func scanJobClaims(ctx context.Context, dir string, visit func(string, jobClaim, error) error) error {
	if err := trustedDir(dir); err != nil {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := f.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			claim, found, err := readJobClaim(path)
			if err == nil && !found {
				continue
			}
			if err == nil {
				if _, idErr := safeID(claim.JobID); idErr != nil {
					err = fmt.Errorf("invalid protected job identity: %w", idErr)
				}
			}
			if err := visit(path, claim, err); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
func validJobCaptureBytes(n int64) bool {
	return n > 0 && n <= int64(config.MaxJobCaptureMiB)<<20
}
func jobStreamCount(program bool) int {
	if program {
		return 2
	}
	return 1
}
func jobStorageAdd(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

// Allocated blocks are already reflected in Statfs.Bavail. Reserve only
// possible additional growth of a known active/pending stream, never the
// bytes of completed artifacts or all hypothetical future slot admissions.
func jobRingGrowth(path string, capacity int64) int64 {
	need := capacity + jobLogHeaderSize
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > need {
		return need
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Blocks < 0 {
		return need
	}
	if st.Blocks >= (need+511)/512 {
		return 0
	}
	return max(0, need-st.Blocks*512)
}

type jobStorageObservation struct {
	activeKindCounts
	growth int64
}

func (o jobStorageObservation) growthReserve() int64 {
	return jobStorageAdd(jobStateOverheadBytes, o.growth)
}
func observeJobStorage(ctx context.Context, jobsDir, excludeID string) (jobStorageObservation, error) {
	var o jobStorageObservation
	ids, err := activeAgentUnitIDsContext(ctx)
	if err != nil {
		return o, err
	}
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = false
	}
	dir := filepath.Join(jobsDir, "claims")
	err = visitJobClaims(ctx, dir, func(_ string, c jobClaim) error {
		observed, live := active[c.JobID]
		if live {
			if observed {
				return errors.New("duplicate persistent job identity")
			}
			active[c.JobID] = true
			if c.Workspace == "" {
				return errors.New("active Agent unit lacks a trusted job record")
			}
			switch c.Kind {
			case "task":
				o.tasks++
			case "service":
				o.services++
			default:
				return errors.New("active Agent unit kind is untrusted")
			}
		}
		if c.JobID == excludeID || (!live && c.State != "launching" && !(c.State == "claimed" && c.CaptureBytes != 0)) {
			return nil
		}
		growth, err := jobClaimGrowth(jobsDir, c)
		if err != nil {
			return err
		}
		o.growth = jobStorageAdd(o.growth, growth)
		return nil
	})
	if os.IsNotExist(err) && len(ids) == 0 {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	for _, seen := range active {
		if !seen {
			return o, errors.New("active Agent unit lacks a trusted job record")
		}
	}
	return o, nil
}

// Even a not-yet-visible launch may have reached PID1. Count its
// outstanding storage obligations without relying on a worker exit marker.
func jobClaimGrowth(jobsDir string, c jobClaim) (int64, error) {
	capacity, streams := c.CaptureBytes, c.CaptureStreams
	paths := jobPathsFor(jobsDir, c.JobID)
	if capacity == 0 {
		capacity = maxJobLogBytes
		streams = 1
		if _, err := os.Lstat(paths.stderr); err == nil {
			streams = 2
		} else if !os.IsNotExist(err) {
			return 0, err
		}
	}
	growth := jobRingGrowth(paths.log, capacity)
	if streams == 2 {
		growth = jobStorageAdd(growth, jobRingGrowth(paths.stderr, capacity))
	}
	return growth, nil
}

// On PID1 uncertainty preserve the prior conservative floor and all known
// variable-capacity growth obligations. Do not silently assume that an old
// fixed 8 MiB bound covers a new opt-in larger lazy capture.
func conservativeJobGrowthReserve(ctx context.Context, jobsDir, excludeID string) (int64, error) {
	growth := int64(0)
	var firstErr error
	err := scanJobClaims(ctx, filepath.Join(jobsDir, "claims"), func(_ string, c jobClaim, readErr error) error {
		if readErr != nil {
			if firstErr == nil {
				firstErr = readErr
			}
			return nil
		}
		if c.JobID == excludeID || c.State == "failed" || c.CaptureBytes == 0 {
			return nil
		}
		n, err := jobClaimGrowth(jobsDir, c)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return nil
		}
		growth = jobStorageAdd(growth, n)
		return nil
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return jobStorageAdd(legacyUnknownJobReserve(), growth), errors.Join(firstErr, err)
}

// Called after files and the protected claimed record exist, before dispatch.
// The shared spool lock serializes actual allocation and disk observation.
func (s *Server) reserveJobRings(paths []string, capacity int64) error {
	if !validJobCaptureBytes(capacity) || (len(paths) != 1 && len(paths) != 2) {
		return errors.New("invalid persistent job ring capacity")
	}
	jobsDir := filepath.Dir(paths[0])
	id := strings.TrimSuffix(filepath.Base(paths[0]), ".log")
	s.syncSpoolMu.Lock()
	defer s.syncSpoolMu.Unlock()
	observed, err := observeJobStorage(context.Background(), jobsDir, id)
	// Keep the previous conservative reserve for a transient unavailable PID1
	// view. New launch still passed the separate trusted activity admission.
	reserve := observed.growthReserve()
	if err != nil {
		reserve, err = conservativeJobGrowthReserve(context.Background(), jobsDir, id)
		if err != nil {
			return fmt.Errorf("job storage obligations unavailable: %w", err)
		}
	}
	need := (capacity + jobLogHeaderSize) * int64(len(paths))
	required := jobStorageAdd(reserve, need)
	safe, free, err := jobStateHasReserve(jobsDir, required)
	if err != nil {
		return fmt.Errorf("inspect job ring disk capacity: %w", err)
	}
	if !safe {
		return fmt.Errorf("job rings need %d bytes while preserving growth and overhead; %d available, %d required", need, free, required)
	}
	for _, path := range paths {
		if err := s.prepareJobRing(path, capacity, len(paths) == 1, reserve); err != nil {
			return err
		}
	}
	return nil
}
func (s *Server) prepareJobRing(path string, capacity int64, merged bool, reserve int64) error {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Fallocate(int(f.Fd()), 0, 0, capacity+jobLogHeaderSize); err != nil {
		// Existing merged Bash jobs worked on filesystems without fallocate.
		// Keep that native path, with the protected claim accounting for its
		// outstanding growth and the audit reserve raised before dispatch.
		// Structured jobs already required physical allocation for stderr.
		if !merged || !(errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)) {
			return fmt.Errorf("reserve job ring blocks: %w", err)
		}
		if s.audit != nil {
			s.audit.EnsureSafetyReserve(jobStorageAdd(reserve, capacity+jobLogHeaderSize))
		}
	}
	if err := writeJobLogHeader(f, jobLogHeader{Capacity: capacity}); err != nil {
		return err
	}
	return f.Sync()
}
