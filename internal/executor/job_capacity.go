package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// This bounded, read-only PID1 view is shared by admission and discovery.
// Never return systemctl's unit descriptions: they can include shell text.
func activeAgentUnitIDs() ([]string, error) {
	return activeAgentUnitIDsContext(context.Background())
}

func activeAgentUnitIDsContext(parent context.Context) ([]string, error) {
	// Shared bounded process/pipe wait applies to both admission (under
	// jobsMu) and passive discovery, including inherited stdout/stderr.
	// Preserve the caller's earlier cancellation deadline.
	result, err := runBoundedJobSystemd(parent, jobSystemdProbeTimeout, "systemctl", "list-units", "--type=service",
		"--state=activating,active,deactivating,reloading",
		"--no-legend", "--no-pager", "ai-job-*.service")
	if err != nil {
		return nil, fmt.Errorf("systemd job inventory unavailable: %w", err)
	}
	if result.Truncated {
		return nil, errors.New("systemd job inventory exceeds bound")
	}
	ids := make([]string, 0, maxActivePersistentJobs+maxActivePersistentServices)
	seen := map[string]bool{}
	for _, line := range strings.Split(result.Output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		unit := fields[0]
		if !strings.HasPrefix(unit, "ai-job-") || !strings.HasSuffix(unit, ".service") {
			return nil, errors.New("systemd job inventory contains unrecognized unit")
		}
		id := strings.TrimSuffix(strings.TrimPrefix(unit, "ai-job-"), ".service")
		if _, err := safeID(id); err != nil || seen[id] {
			return nil, errors.New("systemd job inventory contains untrusted identity")
		}
		seen[id] = true
		ids = append(ids, id)
		if len(ids) > maxActivePersistentJobs+maxActivePersistentServices {
			return nil, errors.New("active Agent units exceed configured total capacity")
		}
	}
	return ids, nil
}

type activeKindCounts struct{ tasks, services int }

func activeAgentJobKindCounts(jobsDir string) (activeKindCounts, error) {
	return activeAgentJobKindCountsContext(context.Background(), jobsDir)
}
func activeAgentJobKindCountsContext(ctx context.Context, jobsDir string) (activeKindCounts, error) {
	observed, err := observeJobStorage(ctx, jobsDir, "")
	return observed.activeKindCounts, err
}
