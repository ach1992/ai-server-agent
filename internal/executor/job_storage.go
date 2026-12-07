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
	"time"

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
	return jobFileGrowth(path, capacity+jobLogHeaderSize)
}
func jobFileGrowth(path string, need int64) int64 {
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
	growth         int64
	inventoryKnown bool
	growthClaims   map[string]string
}

func (o jobStorageObservation) growthReserve() int64 {
	return jobStorageAdd(jobStateOverheadBytes, o.growth)
}
func observeJobStorage(ctx context.Context, jobsDir, excludeID string) (jobStorageObservation, error) {
	o := jobStorageObservation{growthClaims: make(map[string]string)}
	ids, err := activeAgentUnitIDsContext(ctx)
	if err != nil {
		return o, err
	}
	o.inventoryKnown = true
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = false
	}
	dir := filepath.Join(jobsDir, "claims")
	err = visitJobClaims(ctx, dir, func(path string, c jobClaim) error {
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
		if c.JobID == excludeID || !jobMayGrow(c, live) {
			return nil
		}
		growth, err := jobClaimGrowth(jobsDir, c)
		if err != nil {
			return err
		}
		o.growth = jobStorageAdd(o.growth, growth)
		if growth > 0 {
			o.growthClaims[path] = c.JobID
		}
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

// Every production started transition is serialized by jobsMu, including
// replay and stale-launch reconciliation. Bracket the protected publication,
// not systemd-run or the running job, so concurrent reserve observations
// cannot combine pre-publication PID1 membership with a later started claim.
func (s *Server) publishStartedJobClaim(path string, claim jobClaim) error {
	s.jobStartPublication.Add(1)
	defer s.jobStartPublication.Add(1)
	claim.State = "started"
	return updateJobClaim(path, claim)
}

// Readers need not hold a lock across native inventory or history I/O.
// Only a real overlapping started publication requires re-observation.
// Do not commit derived cache changes from an invalidated observation.
// While a publication is in progress, wait with the caller's cancellation
// rather than spinning; an even stable generation covers the entire read.
func (s *Server) observeStableJobStorage(ctx context.Context, observe func() error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		generation := s.jobStartPublication.Load()
		if generation&1 != 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		err := observe()
		if canceled := ctx.Err(); canceled != nil {
			return canceled
		}
		if s.jobStartPublication.Load() == generation {
			return err
		}
		// A claim may have transitioned from launching to started after
		// PID1 was observed. Discard that mixed view, including errors,
		// and obtain a new native snapshot. No effect is re-dispatched.
	}
}

func jobMayGrow(c jobClaim, live bool) bool {
	return live || (!c.VerifiedStopped && (c.State == "launching" || c.State == "claimed" && c.CaptureBytes != 0))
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
	if c.PlanStages > 0 {
		growth = jobStorageAdd(growth, jobFileGrowth(paths.planManifest, int64(c.PlanStages)*planManifestSize))
		growth = jobStorageAdd(growth, jobFileGrowth(paths.planJournal, int64(c.PlanStages)*2*planEventSize))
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

// readJobStorageReserve is the raw observation for a serialized or generation-validated read.
// An unavailable PID1 inventory can use a complete conservative claim scan;
// a malformed/unclassified protected inventory cannot establish its reserve.
func readJobStorageReserve(ctx context.Context, jobsDir string) (reserve int64, reliable bool, err error) {
	observed, err := observeJobStorage(ctx, jobsDir, "")
	if err == nil {
		return observed.growthReserve(), true, nil
	}
	if observed.inventoryKnown {
		return 0, false, err
	}
	reserve, fallbackErr := conservativeJobGrowthReserve(ctx, jobsDir, "")
	if fallbackErr != nil {
		return 0, false, errors.Join(err, fallbackErr)
	}
	return reserve, false, nil
}

// Synchronous admission holds syncSpoolMu, not jobsMu: new rings cannot
// be prepared during this read, but a previously prepared job may publish
// started. Use the same publication-aware observation as audit.
func (s *Server) jobStorageReserveContext(ctx context.Context, jobsDir string) (reserve int64, reliable bool, err error) {
	err = s.observeStableJobStorage(ctx, func() error {
		var readErr error
		reserve, reliable, readErr = readJobStorageReserve(ctx, jobsDir)
		return readErr
	})
	if err != nil {
		return 0, false, err
	}
	return reserve, reliable, nil
}

// The initial observation recovers legacy or interrupted lazy rings. Later
// ordinary audit events inspect only outstanding growth locators, never the
// retained history. New lazy obligations are published before dispatch under
// the same lock; physical allocations require no additional reservation.
func (s *Server) auditJobStorageReserve() (int64, error) {
	s.jobReserveMu.Lock()
	defer s.jobReserveMu.Unlock()
	ctx := context.Background()
	jobsDir := filepath.Join(s.cfg.StateDir, "jobs")
	if s.jobReserveClaims == nil {
		var observed jobStorageObservation
		var reserve int64
		var reliable bool
		err := s.observeStableJobStorage(ctx, func() error {
			var err error
			observed, err = observeJobStorage(ctx, jobsDir, "")
			reliable = err == nil
			if reliable {
				reserve = observed.growthReserve()
				return nil
			}
			if observed.inventoryKnown {
				return err
			}
			var fallbackErr error
			reserve, fallbackErr = conservativeJobGrowthReserve(ctx, jobsDir, "")
			if fallbackErr != nil {
				return errors.Join(err, fallbackErr)
			}
			return nil
		})
		if err != nil {
			return 0, err
		}
		// Do not initialize from incomplete or invalidated live inventory.
		if reliable {
			s.jobReserveClaims = observed.growthClaims
		}
		return reserve, nil
	}
	if len(s.jobReserveClaims) == 0 {
		return jobStateOverheadBytes, nil
	}
	var reserve int64
	var discharged []string
	err := s.observeStableJobStorage(ctx, func() error {
		var err error
		reserve, discharged, err = s.observeTrackedJobStorage(ctx, jobsDir)
		return err
	})
	if err != nil {
		return 0, err
	}
	// Commit removals only after the complete observation was confirmed
	// stable. A mixed snapshot must never erase an active lazy locator.
	for _, path := range discharged {
		delete(s.jobReserveClaims, path)
	}
	return reserve, nil
}

// Called with jobReserveMu held. No mutation of the protected locator map
// until the caller establishes that PID1 and the claim observations agree
// across the started-publication boundary.
func (s *Server) observeTrackedJobStorage(ctx context.Context, jobsDir string) (int64, []string, error) {
	ids, err := activeAgentUnitIDsContext(ctx)
	if err != nil {
		// The existing conservative fallback is safe only on a complete scan.
		reserve, err := conservativeJobGrowthReserve(ctx, jobsDir, "")
		return reserve, nil, err
	}
	active := make(map[string]bool, len(ids))
	for _, id := range ids {
		active[id] = true
	}
	reserve := jobStateOverheadBytes
	var discharged []string
	for path, id := range s.jobReserveClaims {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		c, found, err := readJobClaim(path)
		if err != nil {
			return 0, nil, err
		}
		if !found {
			// Only root-controlled retention removes a protected claim.
			// Missing live identity, however, cannot establish a reservation.
			if active[id] {
				return 0, nil, fmt.Errorf("active lazy job %s lost its protected claim", id)
			}
			discharged = append(discharged, path)
			continue
		}
		if c.JobID != id {
			return 0, nil, fmt.Errorf("lazy job %s protected identity changed", id)
		}
		if !jobMayGrow(c, active[id]) {
			discharged = append(discharged, path)
			continue
		}
		growth, err := jobClaimGrowth(jobsDir, c)
		if err != nil {
			return 0, nil, err
		}
		if growth == 0 {
			discharged = append(discharged, path)
		}
		reserve = jobStorageAdd(reserve, growth)
	}
	return reserve, discharged, nil
}

// Called after files and the protected claimed record exist, before dispatch.
// The shared spool lock serializes actual allocation and disk observation.
func (s *Server) reserveJobRings(paths []string, capacity int64, claimPath string) error {
	return s.reserveJobStorage(paths, capacity, claimPath, nil)
}

func (s *Server) reserveJobStorage(paths []string, capacity int64, claimPath string, plan *JobPlan) error {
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
		if observed.inventoryKnown {
			return fmt.Errorf("job storage obligations unavailable: %w", err)
		}
		reserve, err = conservativeJobGrowthReserve(context.Background(), jobsDir, id)
		if err != nil {
			return fmt.Errorf("job storage obligations unavailable: %w", err)
		}
	}
	need := (capacity + jobLogHeaderSize) * int64(len(paths))
	if plan != nil {
		need = jobStorageAdd(need, planMetadataSize(len(plan.Stages)))
	}
	required := jobStorageAdd(reserve, need)
	safe, free, err := jobStateHasReserve(jobsDir, required)
	if err != nil {
		return fmt.Errorf("inspect job ring disk capacity: %w", err)
	}
	if !safe {
		return fmt.Errorf("job rings need %d bytes while preserving growth and overhead; %d available, %d required", need, free, required)
	}
	for _, path := range paths {
		if err := s.prepareJobRing(path, capacity, len(paths) == 1, claimPath, id); err != nil {
			return err
		}
	}
	if plan != nil {
		return s.preparePlanMetadata(jobPathsFor(jobsDir, id), plan)
	}
	return nil
}
func (s *Server) prepareJobRing(path string, capacity int64, merged bool, claimPath, id string) error {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	allocate := func(fd int, size int64) error { return unix.Fallocate(fd, 0, 0, size) }
	if s.jobRingAllocateTestHook != nil {
		allocate = s.jobRingAllocateTestHook
	}
	if err := allocate(int(f.Fd()), capacity+jobLogHeaderSize); err != nil {
		// Existing merged Bash jobs worked on filesystems without fallocate.
		// Keep that native path, with the protected claim accounting for its
		// outstanding growth and the audit observer enabled before dispatch.
		// Structured jobs already required physical allocation for stderr.
		if !merged || !(errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)) {
			return fmt.Errorf("reserve job ring blocks: %w", err)
		}
		s.jobReserveMu.Lock()
		if claimPath == "" {
			s.jobReserveClaims = nil
		} else if s.jobReserveClaims != nil {
			s.jobReserveClaims[claimPath] = id
		}
		s.jobReserveMu.Unlock()
	}
	if err := writeJobLogHeader(f, jobLogHeader{Capacity: capacity}); err != nil {
		return err
	}
	return f.Sync()
}
