package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/config"
	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type admissionMemorySample struct{ RSS, HWM int64 }

func admissionMemoryRead(t *testing.T, pid int) admissionMemorySample {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	var out admissionMemorySample
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if fields[0] == "VmRSS:" || fields[0] == "VmHWM:" {
			n, err := strconv.ParseInt(fields[1], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if fields[0] == "VmRSS:" {
				out.RSS = n
			} else {
				out.HWM = n
			}
		}
	}
	if out.RSS <= 0 || out.HWM <= 0 {
		t.Fatalf("invalid memory sample pid=%d: %+v", pid, out)
	}
	return out
}

func admissionProbeProcess(t *testing.T, binary string, args []string, env []string) int {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = append(os.Environ(), env...)
	log, err := os.CreateTemp(t.TempDir(), "process-log")
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		_ = log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = log.Close()
		if t.Failed() {
			if b, err := os.ReadFile(log.Name()); err == nil {
				t.Logf("fixture %s: %s", filepath.Base(binary), string(b))
			}
		}
	})
	return cmd.Process.Pid
}

// Run manually on a disk-backed scratch filesystem. This is a resource
// observation, not an arbitrary RSS threshold or a general load benchmark.
// Both modes use fresh isolated processes and identical large valid inputs.
func TestWorkerAdmissionMemoryComparison(t *testing.T) {
	if os.Getenv("ASA_WORKER_ADMISSION_MEMORY_PROBE") != "1" {
		t.Skip("opt-in resource measurement")
	}
	if os.Geteuid() == 0 {
		t.Fatal("use the unprivileged development account")
	}
	binDir := t.TempDir()
	agent := filepath.Join(binDir, "agent")
	execFixture := filepath.Join(binDir, "executor.test")
	for _, args := range [][]string{{"build", "-trimpath", "-o", agent, "./cmd/ai-server-agent"}, {"test", "-c", "-o", execFixture, "./internal/executor"}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = filepath.Join("..", "..")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build fixture: %v %s", err, b)
		}
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	for _, wait := range []int{0, 5} {
		t.Run(fmt.Sprintf("wait-%d", wait), func(t *testing.T) {
			cfg := testConfig(t, "bearer")
			root := t.TempDir()
			cfg.WorkspaceDir = filepath.Join(root, "work")
			cfg.StateDir = filepath.Join(root, "state")
			cfg.LogDir = filepath.Join(root, "logs")
			cfg.ExecutorSocket = filepath.Join(root, "executor.sock")
			cfg.WorkerUser, cfg.AgentUser = u.Username, u.Username
			settings := config.DefaultRuntimeSettings()
			settings.WorkerCommandSlots = 2
			settings.WorkerAdmissionWaitSeconds = wait
			cfg.Runtime = &settings
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			cfg.ListenAddress = l.Addr().String()
			_ = l.Close()
			for _, dir := range []string{cfg.WorkspaceDir, cfg.StateDir, cfg.LogDir, filepath.Join(cfg.StateDir, "worker-home"), filepath.Join(cfg.StateDir, "jobs")} {
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(cfg.ExecutorToken), "audit-fingerprint.key"), []byte("v1:"+strings.Repeat("a", 64)+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "config.json")
			if err := config.Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			executorPID := admissionProbeProcess(t, execFixture, []string{"-test.run=^TestWorkerAdmissionMemoryExecutorFixture$", "-test.timeout=60s"}, []string{"ASA_ADMISSION_FIXTURE_CONFIG=" + path, "ASA_ADMISSION_FIXTURE_BINARY=" + agent})
			agentPID := admissionProbeProcess(t, agent, []string{"-config", path, "serve"}, nil)
			httpClient := &http.Client{Timeout: 15 * time.Second, Transport: bearerRoundTripper{token: "mcp-token"}}
			defer httpClient.CloseIdleConnections()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			base := "http://" + cfg.ListenAddress
			for {
				res, e := httpClient.Get(base + cfg.HealthPath)
				if e == nil {
					_ = res.Body.Close()
					if res.StatusCode == 200 {
						break
					}
				}
				if ctx.Err() != nil {
					t.Fatal(ctx.Err())
				}
				time.Sleep(20 * time.Millisecond)
			}
			client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "admission-memory-probe", Version: "v1"}, nil)
			session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: base + cfg.MCPPath, HTTPClient: httpClient}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			type result struct {
				resp executor.Response
				err  error
			}
			call := func(ctx context.Context, name string, args map[string]any) result {
				raw, err := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
				if err != nil {
					return result{err: err}
				}
				b, err := json.Marshal(raw.StructuredContent)
				if err != nil {
					return result{err: err}
				}
				var resp executor.Response
				err = json.Unmarshal(b, &resp)
				return result{resp, err}
			}
			capacity := func() *executor.RuntimeCapacity {
				r := call(ctx, "runtime_list", nil)
				if r.err != nil || !r.resp.OK || r.resp.RuntimeCapacity == nil {
					t.Fatalf("capacity: %v %+v", r.err, r.resp)
				}
				return r.resp.RuntimeCapacity
			}
			await := func(active, waiting int) {
				deadline := time.Now().Add(3 * time.Second)
				for {
					r := capacity()
					if r.WorkersActive == active && r.WorkersWaiting == waiting {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("capacity wanted %d/%d: %+v", active, waiting, r)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			await(2, 0)
			baselineA, baselineE := admissionMemoryRead(t, agentPID), admissionMemoryRead(t, executorPID)
			type pair struct{ A, E admissionMemorySample }
			peak := pair{baselineA, baselineE}
			sample := func() {
				a, e := admissionMemoryRead(t, agentPID), admissionMemoryRead(t, executorPID)
				peak.A.RSS = max(peak.A.RSS, a.RSS)
				peak.A.HWM = max(peak.A.HWM, a.HWM)
				peak.E.RSS = max(peak.E.RSS, e.RSS)
				peak.E.HWM = max(peak.E.HWM, e.HWM)
			}
			const payload = 768 << 10
			requestArgs := func(i int) map[string]any {
				content := strings.Repeat(string(rune('a'+i)), payload)
				edits := make([]map[string]any, 3)
				for j := range edits {
					edits[j] = map[string]any{"path": fmt.Sprintf("edit-%d-%d.txt", i, j), "content": content, "must_not_exist": true}
				}
				return map[string]any{"workspace": cfg.WorkspaceDir, "edits": edits}
			}
			firstCtx, cancelFirst := context.WithCancel(ctx)
			defer cancelFirst()
			results := []chan result{make(chan result, 1), make(chan result, 1)}
			go func() { results[0] <- call(firstCtx, "workspace_apply_edits", requestArgs(0)) }()
			go func() { results[1] <- call(ctx, "workspace_apply_edits", requestArgs(1)) }()
			var occupied pair
			if wait == 0 {
				for _, ch := range results {
					r := <-ch
					if r.err != nil || r.resp.ErrorCode != "resource_limit" || r.resp.AdmissionReason != "wait_disabled" {
						t.Fatalf("fail-fast result: %v %s %s", r.err, r.resp.ErrorCode, r.resp.AdmissionReason)
					}
				}
				await(2, 0)
				occupied = pair{admissionMemoryRead(t, agentPID), admissionMemoryRead(t, executorPID)}
				sample()
			} else {
				await(2, 2)
				// Keep the same two requests parked long enough to observe
				// retained state; no worker subprocesses are launched yet.
				for i := 0; i < 15; i++ {
					sample()
					time.Sleep(20 * time.Millisecond)
				}
				occupied = pair{admissionMemoryRead(t, agentPID), admissionMemoryRead(t, executorPID)}
				r := call(ctx, "workspace_stat", map[string]any{"workspace": cfg.WorkspaceDir, "path": "not-created"})
				if r.err != nil || r.resp.AdmissionReason != "wait_queue_full" {
					t.Fatalf("queue boundary: %v %s", r.err, r.resp.AdmissionReason)
				}
				cancelFirst()
				if r := <-results[0]; r.err == nil && r.resp.OK {
					t.Fatal("canceled write succeeded")
				}
				await(2, 1)
			}
			t.Logf("ADMISSION_MEMORY wait=%d slots=2 requests=2 content_each=%d KiB pending=%d agent_baseline=%+v agent_occupied=%+v agent_saturated_peak=%+v executor_baseline=%+v executor_occupied=%+v executor_saturated_peak=%+v (KiB)", wait, 3*payload/1024, func() int {
				if wait == 0 {
					return 0
				}
				return 2
			}(), baselineA, occupied.A, peak.A, baselineE, occupied.E, peak.E)
			if err := os.WriteFile(filepath.Join(cfg.WorkspaceDir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if wait > 0 {
				r := <-results[1]
				if r.err != nil || !r.resp.OK {
					t.Fatalf("released write failed: %v %s", r.err, r.resp.ErrorCode)
				}
			}
			await(0, 0)
			for i := 0; i < 2; i++ {
				for j := 0; j < 3; j++ {
					p := filepath.Join(cfg.WorkspaceDir, fmt.Sprintf("edit-%d-%d.txt", i, j))
					if wait > 0 && i == 1 {
						b, err := os.ReadFile(p)
						if err != nil || len(b) != payload || string(b) != strings.Repeat("b", payload) {
							t.Fatalf("released edit wrong: %s %v", p, err)
						}
					} else if _, err := os.Stat(p); !os.IsNotExist(err) {
						t.Fatalf("unadmitted edit mutated %s: %v", p, err)
					}
				}
			}
			time.Sleep(200 * time.Millisecond)
			t.Logf("ADMISSION_RECOVERED wait=%d active=0 pending=0 agent=%+v executor=%+v (KiB)", wait, admissionMemoryRead(t, agentPID), admissionMemoryRead(t, executorPID))
		})
	}
}
