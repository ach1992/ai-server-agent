package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func makeClientCaptureJPEG(t *testing.T, edge int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, edge, edge))
	rng := rand.New(rand.NewSource(17))
	for y := 0; y < edge; y++ {
		for x := 0; x < edge; x++ {
			img.Set(x, y, color.RGBA{R: uint8(rng.Intn(256)), G: uint8(rng.Intn(256)), B: uint8(rng.Intn(256)), A: 255})
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 40}); err != nil {
		t.Fatal(err)
	}
	if (edge == 360 && (b.Len() <= 32<<10 || b.Len() > browserCaptureTextRawBytes)) ||
		(edge == 700 && (b.Len() <= browserCaptureTextRawBytes || b.Len() > 256<<10)) {
		t.Fatalf("invalid test JPEG boundary size=%d for edge=%d", b.Len(), edge)
	}
	return b.Bytes()
}

// Official MCP SDK verifies typed image vs text-visible base64 and rejection
// of text delivery over budget without disclosing/duplicating image content
// in structured metadata. The executor fixture preserves server-derived
// principal/workspace authority and uses authenticated Unix transport.
func TestBrowserSessionCaptureMCP(t *testing.T) {
	cfg := testConfig(t, "bearer")
	dir, err := os.MkdirTemp("/tmp", "asa-capture-sdk-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg.ExecutorSocket = filepath.Join(dir, "executor.sock")
	ln, err := net.Listen("unix", cfg.ExecutorSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	small, medium, large := makeClientCaptureJPEG(t, 48), makeClientCaptureJPEG(t, 360), makeClientCaptureJPEG(t, 700)
	observed := make(chan executor.Request, 8)
	serverErrors := make(chan error, 1)
	go func() {
		for i := 0; i < 8; i++ {
			c, er := ln.Accept()
			if er != nil {
				serverErrors <- er
				return
			}
			var req executor.Request
			if er = json.NewDecoder(c).Decode(&req); er != nil {
				_ = c.Close()
				serverErrors <- er
				return
			}
			observed <- req
			payload := small
			if i == 2 || i == 3 {
				payload = large
			} else if i == 6 {
				payload = medium
			}
			sha := sha256.Sum256(payload)
			r := executor.Response{OK: true, Status: "captured", SessionID: "stdio_image_fixture", MIMEType: "image/jpeg", CaptureQuality: 40, OutputEncoding: "base64", Output: base64.StdEncoding.EncodeToString(payload), BytesSeen: int64(len(payload)), BytesReturned: int64(len(payload)), FileVersion: "sha256:" + hex.EncodeToString(sha[:])}
			if i == 0 {
				r.CaptureQuality = 15 // opt-in fit metadata (the real-Node fixture proves JPEG policy)
			}
			if i == 4 {
				// The BASE Executor's successful response omitted capture_quality.
				// The new Agent must infer only the legacy requested one-shot quality.
				r.CaptureQuality = 0
			}
			if i == 5 {
				r.RegionVerified, r.CaptureCropX, r.CaptureCropY = true, 800, 40
				r.CaptureWidth, r.CaptureHeight = 48, 48
			}
			if i == 7 {
				// Executor proved the transfer was complete but the JPEG scan
				// was not fully decodable. MCP MUST never synthesize image content
				// or success from this explicit upstream failure.
				r = executor.Response{OK: false, Status: "not_captured", SessionID: "stdio_image_fixture", ErrorCode: "browser_capture_invalid_image", ErrorClass: "data", Error: "captured JPEG cannot be fully decoded; no image delivered"}
			}
			if er = json.NewEncoder(c).Encode(r); er != nil {
				serverErrors <- er
				_ = c.Close()
				return
			}
			_ = c.Close()
		}
	}()
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(srv.Handler())
	defer web.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	hc := web.Client()
	hc.Transport = bearerRoundTripper{base: hc.Transport, token: "mcp-token"}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "typed-screenshot-acceptance", Version: "v0"}, nil)
	session, err := client.Connect(ctx, &mcpsdk.StreamableClientTransport{Endpoint: web.URL + cfg.MCPPath, HTTPClient: hc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(mode string, fit bool, region bool) *mcpsdk.CallToolResult {
		t.Helper()
		params := map[string]any{
			"workspace": "/srv/ai-workspace/reviewed-worktree", "session_id": "stdio_image_fixture",
			"quality": 40, "max_width": 640, "representation": mode, "fit_quality": fit,
		}
		if region {
			params["crop_x"], params["crop_y"], params["max_height"] = 800, 40, 200
		}
		got, er := session.CallTool(ctx, &mcpsdk.CallToolParams{Name: "browser_session_capture", Arguments: params})
		if er != nil {
			t.Fatal(er)
		}
		select {
		case req := <-observed:
			if req.Action != "browser_session_capture" || req.Token != "exec-token" || req.PrincipalID != "direct-default" || req.PrincipalClass != "direct" || req.Root || req.Approval || req.Workspace != "/srv/ai-workspace/reviewed-worktree" || req.SessionID != "stdio_image_fixture" || !strings.Contains(req.Content, `"max_width":640`) {
				t.Fatalf("public screenshot identity/bounds lost: %+v", req)
			}
			var params struct {
				FitQuality bool `json:"fit_quality"`
				CropX      int  `json:"crop_x"`
				CropY      int  `json:"crop_y"`
				MaxHeight  int  `json:"max_height"`
			}
			if err := json.Unmarshal([]byte(req.Content), &params); err != nil || params.FitQuality != fit ||
				(region && (params.CropX != 800 || params.CropY != 40 || params.MaxHeight != 200)) ||
				(!region && (params.CropX != 0 || params.CropY != 0 || params.MaxHeight != 0)) {
				t.Fatalf("fit_quality option lost in authenticated MCP/Executor forwarding: %+v err=%v", req, err)
			}
		case e := <-serverErrors:
			t.Fatal(fmt.Errorf("executor fixture: %w", e))
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return got
	}
	for _, test := range []struct {
		mode      string
		fit       bool
		payload   []byte
		wantError bool
		wantTyped bool
		region    bool
	}{
		{"image", true, small, false, true, false},
		{"base64", false, small, false, false, false},
		{"base64", false, large, true, false, false},
		{"image", false, large, false, true, false},
		{"image", false, small, false, true, false},    // verified BASE Executor response has no capture_quality
		{"image", false, small, false, true, true},     // explicit selected region through real SDK and authenticated Executor IPC
		{"base64", false, medium, false, false, false}, // 32..64 KiB JPEG requires >32 KiB Base64 text
	} {
		got := call(test.mode, test.fit, test.region)
		if got.IsError != test.wantError {
			t.Fatalf("mode=%s len=%d IsError=%t want %t", test.mode, len(test.payload), got.IsError, test.wantError)
		}
		js, err := json.Marshal(got.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		encoded := base64.StdEncoding.EncodeToString(test.payload)
		if test.wantTyped {
			if len(got.Content) != 2 {
				t.Fatalf("typed image must include metadata text and image: %+v", got.Content)
			}
			item, ok := got.Content[1].(*mcpsdk.ImageContent)
			if !ok || item.MIMEType != "image/jpeg" || !bytes.Equal(item.Data, test.payload) {
				t.Fatalf("missing/invalid typed JPEG: %T", got.Content[1])
			}
			if strings.Contains(string(js), encoded) || !strings.Contains(string(js), `"mime_type":"image/jpeg"`) {
				t.Fatalf("structured screenshot leaked base64 or lost MIME metadata: %s", js)
			}
			text := got.Content[0].(*mcpsdk.TextContent).Text
			if len(text) > 700 || !strings.Contains(text, "base64") || !strings.Contains(text, "browser_session_image") || !strings.Contains(text, "client exposes text content") {
				t.Fatalf("fallback guidance missing: %q", text)
			}
			if test.region && (!strings.Contains(string(js), `"capture_region_verified":true`) ||
				!strings.Contains(text, "x=800,y=40,width=48,height=48")) {
				t.Fatalf("selected Browser region missing from typed MCP delivery: %s / %s", js, text)
			}
			if test.fit && (!strings.Contains(string(js), `"capture_quality":15`) || !strings.Contains(text, "quality=15")) {
				t.Fatalf("fitted actual JPEG quality missing from typed MCP output: %s / %s", js, text)
			}
			if !test.fit && (!strings.Contains(string(js), `"capture_quality":40`) || !strings.Contains(text, "quality=40") || strings.Contains(text, "quality=0")) {
				t.Fatalf("HEAD Agent displayed fabricated legacy Executor quality: %s / %s", js, text)
			}
		} else if test.wantError {
			if len(got.Content) != 1 || !strings.Contains(string(js), "too_large") || strings.Contains(string(js), encoded) {
				t.Fatalf("text-only oversize disclosure or silent success: %+v", got)
			}
		} else {
			if len(got.Content) != 1 || len(got.Content[0].(*mcpsdk.TextContent).Text) > 96<<10 || strings.Contains(string(js), encoded) {
				t.Fatalf("Base64 text not bounded or duplicated in structured metadata: %+v", got)
			}
			var delivered executor.Response
			if err := json.Unmarshal([]byte(got.Content[0].(*mcpsdk.TextContent).Text), &delivered); err != nil || delivered.Output != encoded || delivered.BytesReturned != int64(len(test.payload)) {
				t.Fatalf("Base64 was summarized, truncated, or mislabeled: %+v err=%v", delivered, err)
			}
			if len(test.payload) > 32<<10 && len(got.Content[0].(*mcpsdk.TextContent).Text) <= 32<<10 {
				t.Fatalf("text-only Base64 was silently constrained by the generic 32 KiB fallback")
			}
		}
	}
	invalid := call("image", false, false)
	if !invalid.IsError || len(invalid.Content) != 1 {
		t.Fatalf("invalid JPEG must be a single text-only MCP failure, not ImageContent: %+v", invalid)
	}
	if _, ok := invalid.Content[0].(*mcpsdk.TextContent); !ok {
		t.Fatalf("invalid JPEG leaked typed image content: %T", invalid.Content[0])
	}
	failure, err := json.Marshal(invalid.StructuredContent)
	if err != nil || !strings.Contains(string(failure), "browser_capture_invalid_image") || strings.Contains(string(failure), `"mime_type":"image/jpeg"`) {
		t.Fatalf("invalid JPEG claimed usable MIME image data or lacked error classification: %s err=%v", failure, err)
	}
}
