package executor

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
)

// ValidateLegacyJobPlanStorage runs under the existing exclusive management
// lifecycle lock. It is read-only: an incompatible target cannot recover
// plan receipts, and must not replace a binary needed for a possible launch.
// Completed/stopped data are not deleted; export needed receipts before
// rollback because ordinary retention may still expire old job sets.
func ValidateLegacyJobPlanStorage(cfg config.Config) error {
	jobsDir := filepath.Join(cfg.StateDir, "jobs")
	if err := trustedDir(cfg.StateDir); err != nil {
		return err
	}
	if err := trustedDir(jobsDir); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var reader *Server
	var active map[string]bool
	err := visitJobClaims(ctx, filepath.Join(jobsDir, "claims"), func(_ string, c jobClaim) error {
		if c.PlanStages == 0 || c.State == "failed" {
			return nil
		}
		if active == nil {
			ids, err := activeAgentUnitIDsContext(ctx)
			if err != nil {
				return err
			}
			active = make(map[string]bool, len(ids))
			for _, id := range ids {
				active[id] = true
			}
		}
		if active[c.JobID] {
			return fmt.Errorf("plan job %s is active; drain or stop it on the compatible version", c.JobID)
		}
		if c.VerifiedStopped {
			return nil
		}
		if c.State == "claimed" {
			return fmt.Errorf("plan job %s has a pending claim; reconcile the original operation on the compatible version", c.JobID)
		}
		if reader == nil {
			uid := uint32(os.Geteuid())
			if cfg.WorkerUser != "" {
				u, err := user.Lookup(cfg.WorkerUser)
				if err != nil {
					return err
				}
				n, err := strconv.ParseUint(u.Uid, 10, 32)
				if err != nil {
					return err
				}
				uid = uint32(n)
			}
			reader = &Server{cfg: cfg, workerUID: uid}
		}
		paths := jobPathsFor(jobsDir, c.JobID)
		status, _, err := reader.readJobStatusValue(paths.status)
		if err == nil && status != "" && status != jobStatusUnknown && status != jobStatusStopped {
			r := reader.attachPlanStatus(terminalJobResponse(status, c.JobID), Request{JobID: c.JobID, Limit: 1}, c)
			if r.OK && r.Status == "completed" {
				return nil
			}
		}
		return fmt.Errorf("plan job %s has unresolved execution/receipt evidence; recover the original operation or verify exact-unit stop on the compatible version before rollback", c.JobID)
	})
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
