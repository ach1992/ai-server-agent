package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/config"
)

func TestServiceHTTPObservedOutcome(t *testing.T) {
	const secret = "private-outcome-fixture"
	var applied atomic.Int32
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/lost", "/malformed":
			applied.Add(1)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if r.URL.Path == "/malformed" {
				_, _ = fmt.Fprintf(conn, "HTTP/1.1 %s broken\r\n\r\n", secret)
			}
		case "/partial":
			applied.Add(1)
			body := "observed " + secret + " effect"
			w.Header().Set("Content-Length", fmt.Sprint(len(body)+20))
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, body)
		case "/failure":
			applied.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "committed but provider reply failed")
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "native authentication rejected")
		case "/404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "native resource missing")
		default:
			_, _ = fmt.Fprint(w, applied.Load())
		}
	}))
	defer app.Close()
	s, ref := serviceFixture(t, app.URL, "token", "", secret)
	for _, path := range []string{"/lost", "/malformed"} {
		got := useService(s, ref, ServiceUseSpec{Method: "POST", Path: path})
		if got.OK || got.Status != "outcome_uncertain" || got.ErrorCode != "service_http_failed" || got.HTTPStatusCode != 0 || got.HTTPComplete != nil || got.Retryable || got.OperatorHint == "" || strings.Contains(got.Error, secret) {
			t.Fatalf("lost/invalid acknowledgement misclassified or leaked: %+v", got)
		}
	}
	partial := useService(s, ref, ServiceUseSpec{Method: "POST", Path: "/partial"})
	if partial.OK || partial.Status != "http_201" || partial.HTTPStatusCode != 201 || partial.HTTPComplete == nil || *partial.HTTPComplete || partial.ErrorCode != "service_http_read_failed" || partial.Output != "observed [REDACTED] effect" || partial.OperatorHint == "" || partial.Retryable {
		t.Fatalf("partial response lost observed evidence: %+v", partial)
	}
	failed := useService(s, ref, ServiceUseSpec{Method: "POST", Path: "/failure"})
	if failed.OK || failed.HTTPStatusCode != 500 || failed.HTTPComplete == nil || !*failed.HTTPComplete || failed.ErrorCode != "service_http_status" || failed.OperatorHint == "" || failed.Retryable || failed.Output != "committed but provider reply failed" {
		t.Fatalf("provider failure does not prove absent effect: %+v", failed)
	}
	for _, tc := range []struct {
		path   string
		code   int
		output string
	}{
		{"/401", 401, "native authentication rejected"},
		{"/404", 404, "native resource missing"},
	} {
		got := useService(s, ref, ServiceUseSpec{Path: tc.path})
		if got.OK || got.HTTPStatusCode != tc.code || got.HTTPComplete == nil || !*got.HTTPComplete || got.Status != fmt.Sprintf("http_%d", tc.code) || got.ErrorCode != "service_http_status" || got.ExitCode != 1 || got.Output != tc.output {
			t.Fatalf("native HTTP status lost: %+v", got)
		}
	}
	count := useService(s, ref, ServiceUseSpec{Path: "/count"})
	if !count.OK || count.HTTPStatusCode != 200 || count.HTTPComplete == nil || !*count.HTTPComplete || count.Output != "4" || applied.Load() != 4 {
		t.Fatalf("independent readback or no-duplicate-effect proof failed: %+v count=%d", count, applied.Load())
	}
}

func TestServiceHTTPDefinitePreDispatch(t *testing.T) {
	var dispatched atomic.Int32
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { dispatched.Add(1) }))
	s, ref := serviceFixture(t, app.URL, "token", "", "synthetic-credential")
	invalid := useService(s, ref, ServiceUseSpec{Method: "invalid method"})
	if invalid.OK || invalid.Status != "not_started" || invalid.ErrorCode != "invalid_http_request" || dispatched.Load() != 0 {
		t.Fatalf("validation failure must precede dispatch: %+v", invalid)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := s.serviceUseAction(ctx, Request{PrincipalID: "caller", PrincipalClass: "direct", CredentialRef: ref, ServiceUse: ServiceUseSpec{Method: "POST"}})
	if canceled.OK || canceled.Status != "not_started" || dispatched.Load() != 0 {
		t.Fatalf("canceled before dispatch: %+v", canceled)
	}
	app.Close()
	failed := useService(s, ref, ServiceUseSpec{Method: "POST", Path: "/submit?private-fixture-query=omitted"})
	if failed.OK || failed.Status != "not_started" || failed.ErrorCode != "service_http_failed" || failed.HTTPStatusCode != 0 || failed.HTTPComplete != nil || dispatched.Load() != 0 || strings.Contains(failed.Error, "private-fixture-query") {
		t.Fatalf("dial failure must prove no dispatch and avoid URL query echo: %+v", failed)
	}
}

func TestServiceHTTPStatusSurvivesCaptureFailure(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, strings.Repeat("safe response ", 1000))
	}))
	defer app.Close()
	s, ref := serviceFixture(t, app.URL, "token", "", "fixture-secret")
	settings := config.DefaultRuntimeSettings()
	settings.TextFallbackBytes = 4096
	s.cfg.Runtime = &settings
	s.syncSpoolReserveCheckTestHook = func(_ string, _ int64) (bool, int64, error) { return false, 0, nil }
	got := useService(s, ref, ServiceUseSpec{Method: "POST"})
	if got.OK || got.HTTPStatusCode != 503 || got.HTTPComplete == nil || !*got.HTTPComplete || got.Status != "output_incomplete" || got.ErrorCode != "output_capture_unavailable" || got.JobID != "" || got.OperatorHint == "" || !strings.Contains(got.Error, "HTTP 503") || !strings.Contains(got.Error, "disk capacity") {
		t.Fatalf("capture error hid observed HTTP response: %+v", got)
	}
}
