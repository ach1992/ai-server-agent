package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/managedincus"
)

const fixtureGuestUUID = "12345678-1234-1234-1234-123456789abc"
const spiceDiagnostic = "qemu-system-x86_64: There is no option group 'spice'"

func managedSPICEFixture(t *testing.T, mode string) (managedincus.Backend, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "native.json")
	template, err := os.ReadFile("../managedincus/testdata/incus.py.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "incus-mock")
	if err := os.WriteFile(cli, []byte(fmt.Sprintf(string(template), path)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".mode", []byte(mode), 0600); err != nil {
		t.Fatal(err)
	}
	return managedincus.Backend{HostID: "asa_one_host", StateDir: dir, Binary: cli}, path
}

func assertSingleNativeCall(t *testing.T, path string) {
	t.Helper()
	calls, err := os.ReadFile(path)
	if err != nil || string(calls) != "1" {
		t.Fatalf("expected one native call, got %q: %v", calls, err)
	}
}

func TestManagedNativeStartSPICEFixture(t *testing.T) {
	for _, tc := range []struct {
		mode              string
		wantHint, timeout bool
	}{
		{"start_spice_failure", true, false}, {"start_generic_failure", false, false}, {"start_spice_timeout", true, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			b, path := managedSPICEFixture(t, tc.mode)
			guest := `{"instances":[{"name":"guest-a","project":"default","type":"virtual-machine","status":"Stopped","config":{"volatile.uuid":"` + fixtureGuestUUID + `"}}],"snapshots":{}}`
			if err := os.WriteFile(path, []byte(guest), 0600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if tc.timeout {
				deadlineCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				ctx = deadlineCtx
			}
			req := managedincus.Request{Operation: "start", Project: "default", Instance: "guest-a", UUID: fixtureGuestUUID}
			result, err := b.Run(ctx, req, false, "")
			if err == nil {
				t.Fatal("native failed start reported success")
			}
			resp := managedEnvironmentResponse(req, result, err)
			wantDiagnostic := spiceDiagnostic
			if !tc.wantHint {
				wantDiagnostic = "SPICE connection timed out"
			}
			wantSeen := int64(len(wantDiagnostic + "; password=START_FIXTURE_SECRET\n"))
			if !tc.timeout {
				wantSeen += 70001
			}
			if resp.OK || resp.Retryable || resp.ErrorCode != "native_command_failed" || resp.ReasonCode != resp.ErrorCode || resp.Status != "native_command_failed" || resp.ErrorClass != "process" ||
				resp.TimedOut != tc.timeout || resp.OutputEncoding != "utf-8" ||
				!strings.Contains(resp.Output, wantDiagnostic) || !strings.Contains(resp.Output, "[REDACTED]") || strings.Contains(resp.Output, "START_FIXTURE_SECRET") || strings.Contains(resp.Error, wantDiagnostic) ||
				resp.BytesReturned != int64(len(resp.Output)) || resp.BytesSeen != wantSeen || resp.Output != result.Output || resp.ExitCode != result.ExitCode || resp.BytesSeen != result.OutputBytesSeen || resp.OmittedBytes != result.OutputOmittedBytes || resp.Truncated != result.OutputTruncated {
				t.Fatalf("native start evidence lost or unsafe: status=%q code=%q class=%q exit=%d timeout=%t seen=%d returned=%d omitted=%d diagnostic=%q", resp.Status, resp.ErrorCode, resp.ErrorClass, resp.ExitCode, resp.TimedOut, resp.BytesSeen, resp.BytesReturned, resp.OmittedBytes, resp.Output[:min(len(resp.Output), 200)])
			}
			if tc.timeout {
				if resp.ExitCode != -1 || resp.Truncated || resp.OmittedBytes != 0 {
					t.Fatalf("timeout metadata: %+v", resp)
				}
			} else if resp.ExitCode != 45 || !resp.Truncated || resp.OmittedBytes != wantSeen-(64<<10) || len(resp.Output) > 64<<10 {
				t.Fatalf("bounded start metadata: exit=%d seen=%d returned=%d omitted=%d truncated=%t", resp.ExitCode, resp.BytesSeen, resp.BytesReturned, resp.OmittedBytes, resp.Truncated)
			}
			if tc.wantHint {
				if resp.PrerequisiteCode != "qemu_spice_option_unavailable" || !strings.Contains(resp.OperatorHint, "qemu-system-modules-spice") || !strings.Contains(resp.OperatorHint, "For start, inspect the existing guest") || !strings.Contains(resp.OperatorHint, "never blindly retry") {
					t.Fatalf("start hint missing: code=%q hint=%q", resp.PrerequisiteCode, resp.OperatorHint)
				}
			} else if resp.PrerequisiteCode != "" || resp.OperatorHint != "" {
				t.Fatalf("unrelated error classified: code=%q hint=%q", resp.PrerequisiteCode, resp.OperatorHint)
			}
			assertSingleNativeCall(t, path+".start_calls")
			guests, e := b.List(context.Background(), "default")
			if e != nil || len(guests) != 1 || guests[0].UUID != fixtureGuestUUID || guests[0].Status != "Stopped" {
				t.Fatalf("failed start mutated guest: %+v %v", guests, e)
			}
		})
	}
}

func TestManagedConfirmedLaunchSPICEFixture(t *testing.T) {
	// The reconciliation path is shared by both native guest types. Always
	// exercise it on hosts without KVM, and also exercise the VM request when
	// the native KVM preflight can be satisfied. Neither launches a real guest.
	for _, typ := range []string{"container", "virtual-machine"} {
		t.Run(typ, func(t *testing.T) {
			if typ == "virtual-machine" {
				if _, err := os.Stat("/dev/kvm"); err != nil {
					t.Skip("native VM preflight unavailable on fixture host")
				}
			}
			for _, mode := range []string{"launch_then_spice_failure", "launch_then_generic_spice_failure"} {
				t.Run(mode, func(t *testing.T) {
					b, path := managedSPICEFixture(t, mode)
					req := managedincus.Request{Operation: "create", Project: "default", Instance: "guest-a", Image: "images:debian/13", Type: typ, WorkID: "issue262", OperationID: "fixture-create-id", CPU: 1, MemoryMiB: 128, DiskGiB: 1, StoragePool: "default"}
					result, err := b.Run(context.Background(), req, false, "")
					if err != nil || result.Instance == nil {
						t.Fatalf("matching guest creation not reconciled: %+v %v", result, err)
					}
					resp := managedEnvironmentResponse(req, result, err)
					var observed managedincus.Result
					if e := json.Unmarshal([]byte(resp.Output), &observed); e != nil {
						t.Fatal(e)
					}
					wantDiagnostic := spiceDiagnostic
					if mode != "launch_then_spice_failure" {
						wantDiagnostic = "SPICE connection timed out"
					}
					wantSeen := int64(len(wantDiagnostic+"; password=LAUNCH_FIXTURE_SECRET\n")) + 70001
					if !resp.OK || resp.Retryable || resp.ErrorCode != "" || resp.Status != "observed" || observed.Status != "created_but_launch_reported_error" || observed.Instance == nil || observed.Instance.UUID != fixtureGuestUUID || observed.Instance.Status != "Stopped" || observed.Instance.Type != typ || observed.Instance.OperationID != req.OperationID || observed.ExitCode != 45 || observed.TimedOut || !observed.OutputTruncated || observed.OutputBytesSeen != wantSeen || observed.OutputOmittedBytes != wantSeen-(64<<10) || len(observed.Output) > 64<<10 || strings.Contains(observed.Output, "LAUNCH_FIXTURE_SECRET") || !strings.Contains(observed.Output, "[REDACTED]") || observed.Output != result.Output || observed.OutputBytesSeen != result.OutputBytesSeen || observed.OutputOmittedBytes != result.OutputOmittedBytes || observed.OutputTruncated != result.OutputTruncated {
						t.Fatalf("confirmed creation status/identity/evidence lost: ok=%t status=%q native_status=%q guest=%+v exit=%d seen=%d omitted=%d truncated=%t diagnostic=%q", resp.OK, resp.Status, observed.Status, observed.Instance, observed.ExitCode, observed.OutputBytesSeen, observed.OutputOmittedBytes, observed.OutputTruncated, observed.Output[:min(len(observed.Output), 200)])
					}
					if mode == "launch_then_spice_failure" {
						if resp.PrerequisiteCode != "qemu_spice_option_unavailable" || !strings.Contains(observed.Output, spiceDiagnostic) || !strings.Contains(resp.OperatorHint, "qemu-system-modules-spice") || !strings.Contains(resp.OperatorHint, "Do not submit another create") || !strings.Contains(resp.OperatorHint, "startup") {
							t.Fatalf("confirmed launch failure hint missing: code=%q hint=%q", resp.PrerequisiteCode, resp.OperatorHint)
						}
					} else if resp.PrerequisiteCode != "" || resp.OperatorHint != "" || !strings.Contains(observed.Output, "SPICE connection timed out") {
						t.Fatalf("generic launch failure misclassified: code=%q hint=%q", resp.PrerequisiteCode, resp.OperatorHint)
					}
					journal, e := b.Run(context.Background(), managedincus.Request{Operation: "pending_creates"}, false, "")
					if e != nil || len(journal.Pending) != 1 || journal.Pending[0].State != "confirmed" || journal.Pending[0].NativeUUID != fixtureGuestUUID || journal.Pending[0].OperationID != req.OperationID {
						t.Fatalf("confirmed durable intent lost: %+v %v", journal, e)
					}
					repeated, e := b.Run(context.Background(), req, false, "")
					if e != nil || repeated.Status != "reconciled_existing" || repeated.Instance == nil || repeated.Instance.UUID != fixtureGuestUUID {
						t.Fatalf("same create not reconciled: %+v %v", repeated, e)
					}
					assertSingleNativeCall(t, path+".launch_calls")
					if _, e := os.Stat(path + ".start_calls"); !os.IsNotExist(e) {
						t.Fatalf("unexpected automatic start: %v", e)
					}
					guests, e := b.List(context.Background(), "default")
					if e != nil || len(guests) != 1 || guests[0].UUID != fixtureGuestUUID || guests[0].Status != "Stopped" {
						t.Fatalf("unexpected guest mutation: %+v %v", guests, e)
					}
				})
			}
		})
	}
}
