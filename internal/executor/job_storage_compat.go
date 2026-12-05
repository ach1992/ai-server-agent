package executor

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
)

// ValidateLegacyJobStorage is a read-only downgrade preflight. The caller
// holds the management lifecycle lock, which excludes new persistent admissions.
// A settings reset does not change the format or capacity of existing rings.
func ValidateLegacyJobStorage(cfg config.Config) error {
	if cfg.EffectiveRuntime().EffectiveJobCaptureMiB() != config.DefaultJobCaptureMiB ||
		cfg.EffectiveRuntime().EffectiveJobRetainedSets() != config.DefaultJobRetainedSets {
		return fmt.Errorf("nondefault job storage settings require a compatible target")
	}
	dir := filepath.Join(cfg.StateDir, "jobs")
	if err := trustedDir(cfg.StateDir); err != nil {
		return err
	}
	if err := trustedDir(dir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var reader *Server
	statusReader := func() (*Server, error) {
		if reader != nil {
			return reader, nil
		}
		workerUID := uint32(os.Geteuid())
		if cfg.WorkerUser != "" {
			u, err := user.Lookup(cfg.WorkerUser)
			if err != nil {
				return nil, fmt.Errorf("resolve worker owner: %w", err)
			}
			uid, err := strconv.ParseUint(u.Uid, 10, 32)
			if err != nil {
				return nil, err
			}
			workerUID = uint32(uid)
		}
		reader = &Server{cfg: cfg, workerUID: workerUID}
		return reader, nil
	}
	claims, failed := 0, 0
	states := map[string]string{}
	err := visitJobClaims(ctx, filepath.Join(dir, "claims"), func(_ string, c jobClaim) error {
		if _, exists := states[c.JobID]; exists {
			return fmt.Errorf("duplicate protected job identity %s", c.JobID)
		}
		states[c.JobID] = c.State
		claims++
		if c.State == "failed" {
			failed++
		}
		if c.CaptureBytes != 0 && c.CaptureBytes != maxJobLogBytes && (c.State == "claimed" || c.State == "launching") {
			return fmt.Errorf("job %s has a nonlegacy pending capture contract", c.JobID)
		}
		// Historical retention does not protect an unresolved launch from
		// numeric/unknown worker status. A trusted started record or protected
		// verified stop resolves that dispatch ambiguity; ordinary active and
		// completed claims remain compatible. A merely absent PID1 unit is not
		// proof of non-dispatch. Keep the operation identity until reconciled.
		if c.State == "launching" && !c.VerifiedStopped {
			startedPath := jobPathsFor(dir, c.JobID).started
			if _, err := os.Lstat(startedPath); os.IsNotExist(err) {
				return fmt.Errorf("job %s has an unresolved launch that legacy retention cannot safely preserve; reconcile the original job/operation on the compatible version before downgrade", c.JobID)
			} else if err != nil {
				return err
			}
			reader, err := statusReader()
			if err != nil {
				return err
			}
			started, err := reader.jobStarted(startedPath)
			if err != nil {
				return fmt.Errorf("inspect launch evidence for job %s: %w", c.JobID, err)
			}
			if !started {
				return fmt.Errorf("job %s has an unresolved launch that legacy retention cannot safely preserve; reconcile the original job/operation on the compatible version before downgrade", c.JobID)
			}
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if claims > maxPersistentJobClaims || failed > maxFailedJobClaims {
		return fmt.Errorf("existing claim history (%d claims, %d failed) exceeds legacy recovery/retention capacity", claims, failed)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	terminalCandidates := 0
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := entry.Name()
		if strings.HasSuffix(name, ".status") {
			if _, err := safeID(strings.TrimSuffix(name, ".status")); err == nil {
				terminalCandidates++
			}
		}
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		id := strings.TrimSuffix(strings.TrimSuffix(name, ".log"), ".stderr")
		if _, err := safeID(id); err != nil {
			continue
		}
		path := filepath.Join(dir, name)
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		err = func() error {
			defer f.Close()
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
				return fmt.Errorf("cannot inspect job %s log safely: %w", id, err)
			}
			fi, err := f.Stat()
			if err != nil {
				return err
			}
			if !fi.Mode().IsRegular() {
				return fmt.Errorf("job %s log is not a regular file", id)
			}
			h, ring, err := readJobLogHeader(f, fi.Size())
			if err != nil {
				return fmt.Errorf("job %s: %w", id, err)
			}
			if ring && h.Capacity != maxJobLogBytes {
				return fmt.Errorf("job %s retains a %d-byte ring; legacy readers require %d bytes", id, h.Capacity, maxJobLogBytes)
			}
			return nil
		}()
		if err != nil {
			return err
		}
	}
	// Only observe PID1 if the status count could exceed the old retention
	// policy. Unknown or active jobs are never assumed to be safely expired.
	if terminalCandidates > maxCompletedJobArtifacts {
		ids, err := activeAgentUnitIDsContext(ctx)
		if err != nil {
			return err
		}
		active := map[string]bool{}
		for _, id := range ids {
			active[id] = true
		}
		reader, err := statusReader()
		if err != nil {
			return err
		}
		terminal := 0
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".status") {
				continue
			}
			id := strings.TrimSuffix(name, ".status")
			if _, err := safeID(id); err != nil || active[id] {
				continue
			}
			paths := jobPathsFor(dir, id)
			if _, err := os.Lstat(filepath.Join(dir, id+syncSpoolMarkerSuffix)); err == nil {
				continue // in-flight synchronous work is not a terminal set
			} else if !os.IsNotExist(err) {
				return err
			}
			status, _, err := reader.readJobStatusValue(paths.status)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if status == "" && states[id] != "started" {
				started, err := reader.jobStarted(paths.started)
				if err != nil {
					return err
				}
				if !started {
					continue
				}
			}
			terminal++
		}
		if terminal > maxCompletedJobArtifacts {
			return fmt.Errorf("%d retained terminal sets exceed legacy retention of %d", terminal, maxCompletedJobArtifacts)
		}
	}
	return nil
}
