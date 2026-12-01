package mcp

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/manifest"
)

func TestLiveControlPlaneObservation(t *testing.T) {
	const instance = "asa_0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name                        string
		reply                       *executor.Response
		status, reason              string
		versionMatch, instanceMatch string
	}{
		{"same", identityReply(t, ImplementationVersion(), instance), "responding", "", "true", "true"},
		{"different", identityReply(t, "old-build", "other-instance"), "responding", "", "false", "false"},
		{"unknown build", identityReply(t, "source-unknown", ""), "responding", "", "absent", "absent"},
		{"legacy", &executor.Response{Error: "unknown action"}, "unverified", "identity_probe_not_supported", "absent", "absent"},
		{"denied", &executor.Response{Error: "unauthorized"}, "unverified", "executor_authentication_failed", "absent", "absent"},
		{"malformed", &executor.Response{OK: true, Output: "not JSON"}, "unverified", "identity_response_invalid", "absent", "absent"},
		{"no socket", nil, "unverified", "executor_transport_connect", "absent", "absent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t, "bearer")
			cfg.InstanceID = instance
			dir, err := os.MkdirTemp("/tmp", "asa-identity-")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			cfg.ExecutorSocket = filepath.Join(dir, "x.sock")
			if tc.reply != nil {
				ln, err := net.Listen("unix", cfg.ExecutorSocket)
				if err != nil {
					t.Fatal(err)
				}
				defer ln.Close()
				received := make(chan executor.Request, 1)
				go func() {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					defer c.Close()
					var req executor.Request
					if json.NewDecoder(c).Decode(&req) == nil {
						received <- req
						_ = json.NewEncoder(c).Encode(tc.reply)
					}
				}()
				defer func() {
					select {
					case req := <-received:
						if req.Action != "executor_identity" || req.Token != "exec-token" || req.Root || req.Approval || req.Command != "" {
							t.Errorf("unexpected probe: %+v", req)
						}
					default:
						t.Error("authenticated identity probe missing")
					}
				}()
			}
			s, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			// Exercise the actual route once; the remaining peer scenarios
			// only need the same probe, not repeated optional-runtime scans.
			var got *manifest.LiveControlPlane
			if tc.name == "same" {
				req := httptest.NewRequest(http.MethodGet, "/agent-environment.json", nil)
				req.Header.Set("Authorization", "Bearer mcp-token")
				rr := httptest.NewRecorder()
				s.Handler().ServeHTTP(rr, req)
				if rr.Code != 200 {
					t.Fatalf("environment: %d", rr.Code)
				}
				var m manifest.Manifest
				if err := json.Unmarshal(rr.Body.Bytes(), &m); err != nil {
					t.Fatal(err)
				}
				if m.InstanceID != instance {
					t.Fatalf("manifest lost instance identity: %q", m.InstanceID)
				}
				got = m.ControlPlane
			} else {
				got = s.observeControlPlane(context.Background())
			}
			if got == nil || got.AgentVersion != ImplementationVersion() || got.ExecutorStatus != tc.status || got.ExecutorReason != tc.reason {
				t.Fatalf("bad independent observation: %+v", got)
			}
			if ImplementationVersion() == "source-unknown" && tc.name == "same" {
				tc.versionMatch = "absent"
			}
			if ImplementationVersion() == "source-unknown" && tc.name == "different" {
				tc.versionMatch = "absent"
			}
			check := func(field string, value *bool, want string) {
				t.Helper()
				actual := "absent"
				if value != nil {
					if *value {
						actual = "true"
					} else {
						actual = "false"
					}
				}
				if actual != want {
					t.Errorf("%s = %s want %s", field, actual, want)
				}
			}
			check("version_match", got.VersionMatch, tc.versionMatch)
			check("instance_match", got.InstanceMatch, tc.instanceMatch)
		})
	}
}
func identityReply(t *testing.T, version, id string) *executor.Response {
	t.Helper()
	data, err := json.Marshal(executor.ProcessIdentity{Version: version, InstanceID: id})
	if err != nil {
		t.Fatal(err)
	}
	return &executor.Response{OK: true, Output: string(data)}
}
func TestServiceOutcomeInTextFallbackAndTransportCorrelation(t *testing.T) {
	complete := false
	resp := executor.Response{HTTPStatusCode: 201, HTTPComplete: &complete, Status: "http_201", ErrorCode: "service_http_read_failed", RequestID: "req-test", OperatorHint: "Verify target state", Output: strings.Repeat("x", 8000)}
	text := diagnosticTextFallback(resp, 4096)
	for _, marker := range []string{"http_status_code=201", "http_response_complete=false", "req-test", "service_http_read_failed", "Verify target state"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("missing %s: %s", marker, text)
		}
	}
	result, transport, err := executorTransportErrorResult(&executor.CallTransportError{Stage: "receive", RequestID: "req-fixture", OperationID: "op-fixture", Err: context.DeadlineExceeded})
	if err != nil || !result.IsError || transport.RequestID != "req-fixture" || transport.OperationID != "op-fixture" || transport.Status != "outcome_uncertain" || transport.Retryable {
		t.Fatalf("transport evidence: %+v, %v", transport, err)
	}
	wire, _ := json.Marshal(result.Content)
	for _, id := range []string{"req-fixture", "op-fixture", "stage=receive"} {
		if !strings.Contains(string(wire), id) {
			t.Fatalf("lost correlation %s", id)
		}
	}
}
