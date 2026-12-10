package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ach1992/ai-server-agent/internal/browser"
	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type BrowserSessionOpenInput struct {
	ProfileMode       string `json:"profile_mode,omitempty" jsonschema:"shared (default) uses exclusive shared aiworker profile; isolated uses dedicated aibrowser OS identity, private ephemeral cookies/localStorage and no worker workspace access; ZIP traces require isolated"`
	Workspace         string `json:"workspace" jsonschema:"Exact absolute worker workspace/worktree used to bind session authorization"`
	IgnoreHTTPSErrors bool   `json:"ignore_https_errors,omitempty" jsonschema:"Explicit TLS validation exception for an isolated development site; default is secure HTTPS validation"`
	ChromiumSandbox   bool   `json:"chromium_sandbox,omitempty" jsonschema:"Opt-in Linux Chromium namespace/seccomp sandbox, supported only with profile_mode=isolated; fails closed if unsupported or unverified. Default false for host compatibility."`
}
type BrowserSessionIDInput struct {
	Workspace string `json:"workspace" jsonschema:"Exact workspace used when session was opened"`
	SessionID string `json:"session_id" jsonschema:"Opaque per-principal Browser session ID (not sufficient for authorization alone)"`
}

const browserCaptureTextRawBytes = 64 << 10 // opt-in; Base64 expands to ~86 KiB on the wire

type BrowserSessionCaptureInput struct {
	Workspace      string `json:"workspace" jsonschema:"Exact workspace of the Browser session"`
	SessionID      string `json:"session_id" jsonschema:"Principal-bound Browser session identity from browser_session_open"`
	Quality        int    `json:"quality,omitempty" jsonschema:"JPEG quality 15..70, default 40; with fit_quality=true this is the maximum permitted quality"`
	FitQuality     bool   `json:"fit_quality,omitempty" jsonschema:"Optional, default false: try at most three decreasing JPEG qualities in one bounded capture if over 256 KiB; preserves requested viewport crop and reports actual capture_quality; if all fail, returns too_large"`
	MaxWidth       int    `json:"max_width,omitempty" jsonschema:"Optional viewport crop width 320..1024 CSS pixels (default 640), never rescaled"`
	MaxHeight      int    `json:"max_height,omitempty" jsonschema:"Optional viewport crop height 1..720 CSS pixels (default 720); smaller regions help fit detailed pages within 256 KiB"`
	CropX          int    `json:"crop_x,omitempty" jsonschema:"Optional nonnegative viewport-relative left offset in CSS pixels, default 0; must be inside the current viewport"`
	CropY          int    `json:"crop_y,omitempty" jsonschema:"Optional nonnegative viewport-relative top offset in CSS pixels, default 0; must be inside the current viewport"`
	Representation string `json:"representation,omitempty" jsonschema:"image (default): typed MCP image; base64: JPEG <=64 KiB raw (~86 KiB text), otherwise too_large. Both deliver bytes in content blocks, not structured metadata; if unavailable use browser_session_image"`
}

// A single private in-process JPEG at a time; no new storage service.
type BrowserSessionImageInput struct {
	Workspace   string `json:"workspace" jsonschema:"Exact authenticated Browser workspace"`
	SessionID   string `json:"session_id" jsonschema:"Principal-bound Browser session identity"`
	Operation   string `json:"operation" jsonschema:"capture stages one JPEG <=1 MiB; read returns <=8192 raw bytes with SHA256/offset/EOF; discard frees it"`
	Quality     int    `json:"quality,omitempty" jsonschema:"Capture JPEG quality 15..70 (default 70), no implicit resize/fitting"`
	MaxWidth    int    `json:"max_width,omitempty" jsonschema:"Capture viewport crop width 320..1024 (default 1024), no full-page stitching"`
	MaxHeight   int    `json:"max_height,omitempty" jsonschema:"Capture viewport crop height 1..720 (default 720)"`
	CropX       int    `json:"crop_x,omitempty" jsonschema:"Viewport-relative left offset (capture only)"`
	CropY       int    `json:"crop_y,omitempty" jsonschema:"Viewport-relative top offset (capture only)"`
	Offset      int64  `json:"offset,omitempty" jsonschema:"Read byte offset; follow next_offset, stop at EOF"`
	Limit       int    `json:"limit,omitempty" jsonschema:"Read raw bytes 1..8192 (default 8192); choose <=2048 when text-only client fallback is configured to 4096 bytes"`
	FileVersion string `json:"file_version,omitempty" jsonschema:"Required sha256:<64 lowercase hex> returned by capture for read/discard; stale versions never return bytes"`
}

type BrowserSessionTraceInput struct {
	Workspace   string             `json:"workspace" jsonschema:"Exact authenticated Browser session workspace"`
	SessionID   string             `json:"session_id" jsonschema:"Principal-bound managed Browser session ID"`
	Operation   string             `json:"operation" jsonschema:"record: run a single <=30s flow with ZIP trace; read: return at most 8192 raw bytes as base64; discard: explicitly erase cached ZIP"`
	Steps       []browser.FlowStep `json:"steps,omitempty" jsonschema:"1..12 browser_e2e steps, only for record; these can mutate the page and must never be replayed automatically"`
	Offset      int64              `json:"offset,omitempty" jsonschema:"Byte offset for read; use exact next_offset, never infer that output was complete"`
	FileVersion string             `json:"file_version,omitempty" jsonschema:"Required sha256:<64 hex> version returned by record when reading or discarding; stale versions never deliver bytes"`
}

type BrowserSessionFlowInput struct {
	Workspace string             `json:"workspace" jsonschema:"Exact workspace of the Browser session"`
	SessionID string             `json:"session_id" jsonschema:"Opaque Browser session ID returned by browser_session_open"`
	Steps     []browser.FlowStep `json:"steps" jsonschema:"1..12 validated browser_e2e actions; snapshot refs persist across calls until invalidated"`
	TimeoutMS int64              `json:"timeout_ms,omitempty" jsonschema:"Total action timeout 90000ms default, 300000ms maximum"`
}

type BrowserSessionScriptInput struct {
	Workspace string `json:"workspace" jsonschema:"Exact workspace of the authenticated Browser session"`
	SessionID string `json:"session_id" jsonschema:"Principal-bound Browser session identity"`
	Script    string `json:"script" jsonschema:"Playwright JavaScript body executed with page, context, browser and console in the SAME live session; return serializable values, use console.log for bounded output"`
	TimeoutMS int64  `json:"timeout_ms,omitempty" jsonschema:"Execution timeout in milliseconds (default 90000; maximum 300000)"`
}

func (s *Server) registerBrowserSessionTools() {
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_open", Description: "Open a principal/workspace-bound Chromium session. Default shared uses the exclusive worker profile; isolated uses a dedicated Browser OS identity and private scratch without worker workspace file access. Trace ZIPs require isolated mode. chromium_sandbox=true explicitly requests verified Chromium OS sandboxing only for isolated sessions; incompatible hosts fail closed (user namespaces, seccomp, AppArmor). Default off; shared Browser unchanged. session_id alone is not authorization; sessions survive client disconnects, not Executor restart.", Annotations: annotations(false, true, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionOpenInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionOpen(ctx, browser.SessionOptions{Workspace: in.Workspace, IgnoreHTTPSErrors: in.IgnoreHTTPSErrors, ProfileMode: in.ProfileMode, ChromiumSandbox: in.ChromiumSandbox})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_flow", Description: "Execute 1-12 Browser actions in an existing session; stable element refs can persist across calls but expire on navigation/snapshot/detachment. Never auto-retry uncertain side effects.", Annotations: annotations(false, true, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionFlowInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionFlow(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID, Steps: in.Steps, TimeoutMS: in.TimeoutMS})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_script", Description: "Run custom async Playwright JavaScript against the SAME principal/workspace-bound managed page/context/browser, including after protected credential login. Returns serializable result and bounded console.log output; JavaScript may mutate the application and is not auto-retried. The credential value is never passed to script arguments. Uses the existing Browser OS identity/session and 64 KiB script input; close on unknown completion.", Annotations: annotations(false, true, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionScriptInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionScript(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID, Script: in.Script, TimeoutMS: in.TimeoutMS})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_capture", Description: "Viewport JPEG <=1024x720 and 256 KiB. Default typed image; prefer a useful small crop/quality. fit_quality retries up to three lower qualities. Opt-in base64 (<=64 KiB raw JPEG, ~86 KiB text) requires client text content access; neither representation duplicates bytes in structured metadata. If content blocks are unavailable or JPEG exceeds the inline cap, use browser_session_image pinned windows. SHA256; no screenshot file. Old runners reject unsupported crop/fitting.", Annotations: annotations(true, false, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionCaptureInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		if in.Representation != "" && in.Representation != "image" && in.Representation != "base64" {
			resp := executor.Response{Error: "representation must be image or base64", ErrorCode: "invalid_browser_capture", ErrorClass: "validation"}
			return s.responseResult(resp)
		}
		resp, err := s.browser.SessionCapture(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID, CaptureQuality: in.Quality, CaptureMaxWidth: in.MaxWidth, CaptureMaxHeight: in.MaxHeight, CaptureCropX: in.CropX, CaptureCropY: in.CropY, CaptureFitQuality: in.FitQuality})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		if !resp.OK {
			return s.responseResult(resp)
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(resp.Output)
		if err != nil || resp.MIMEType != "image/jpeg" || len(raw) == 0 || len(raw) > 256<<10 || int64(len(raw)) != resp.BytesReturned {
			return executorTransportErrorResult(errors.New("verified Browser capture payload unavailable"))
		}
		if in.Representation == "base64" {
			if len(raw) > browserCaptureTextRawBytes {
				denied := executor.Response{Error: "JPEG exceeds 64 KiB raw Base64-text delivery budget; use representation=image (default) or reduce the crop/quality, otherwise use browser_session_image pinned reads", ErrorCode: "too_large", ErrorClass: "resource", ReasonCode: "too_large", Status: "not_delivered", SessionID: resp.SessionID, FileVersion: resp.FileVersion, MIMEType: "image/jpeg", BytesSeen: int64(len(raw))}
				return s.responseResult(denied)
			}
			// Explicit Base64 is an opt-in data representation, NOT an ordinary
			// text-only diagnostic fallback. The generic runtime text budget
			// defaults to 32 KiB and would silently summarize a valid 64 KiB
			// JPEG instead of delivering its ~86 KiB encoded text. Keep the
			// complete bounded JSON payload only in TextContent; do not also
			// duplicate it in structuredContent or auto-switch representations.
			encoded, err := json.Marshal(resp)
			if err != nil {
				return nil, executor.Response{}, err
			}
			meta := resp
			meta.Output = ""
			meta.OutputEncoding = "none"
			return textResult(string(encoded), false), meta, nil
		}
		// Do not duplicate the base64 payload into structuredContent: a
		// text-only AI client should see concise metadata, never a silently
		// omitted or multi-megabyte string represented as complete delivery.
		meta := resp
		meta.Output = ""
		meta.OutputEncoding = "none"
		summary := fmt.Sprintf("Browser JPEG screenshot captured: %d bytes, %s, quality=%d, digest %s. If image content is unavailable, use representation=base64 only if the client exposes text content (64 KiB raw cap); otherwise use browser_session_image pinned reads. No persistent artifact was created.", len(raw), resp.MIMEType, resp.CaptureQuality, resp.FileVersion)
		if resp.RegionVerified {
			summary = fmt.Sprintf("Browser viewport region x=%d,y=%d,width=%d,height=%d; %s", resp.CaptureCropX, resp.CaptureCropY, resp.CaptureWidth, resp.CaptureHeight, summary)
		}
		return &mcpsdk.CallToolResult{Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: summary}, &mcpsdk.ImageContent{Data: raw, MIMEType: "image/jpeg"}}}, meta, nil
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_image", Description: "When direct screenshot content is unavailable (even for small JPEGs), or JPEG exceeds the 256 KiB inline cap: stage ONE <=1 MiB viewport JPEG inside the authenticated managed Browser process, retrieve pinned <=8192-byte Base64 windows (limit<=2048 for small text-only fallback) with next_offset/EOF and SHA-256, then explicitly discard or close the session. No public link, full-image broker buffer, persistent file or native ChatGPT download is created. Use smaller regions if >1 MiB; bounded windows remain available within the session lease. Requires compatible installed Agent/Executor; image content remains client-dependent.", Annotations: annotations(false, true, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionImageInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionImage(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID, ImageOperation: in.Operation, ImageOffset: in.Offset, ImageLimit: in.Limit, ImageVersion: in.FileVersion, CaptureQuality: in.Quality, CaptureMaxWidth: in.MaxWidth, CaptureMaxHeight: in.MaxHeight, CaptureCropX: in.CropX, CaptureCropY: in.CropY})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_trace", Description: "Only for isolated Browser sessions: record one flow to an OS-private ZIP (max 16 MiB on disk), read SHA256-pinned base64 windows (8192 raw bytes per call, within the authenticated session lease), or discard. Recording may change the page: never replay uncertain actions. The ZIP is retained only within the Browser session; no public URL or whole-ZIP memory copy.", Annotations: annotations(false, true, false, true)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionTraceInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionTrace(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID, Steps: in.Steps, TraceOperation: in.Operation, TraceOffset: in.Offset, TraceVersion: in.FileVersion})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_status", Description: "Inspect own Browser session running/uncertain state with principal/workspace checks. No profile or page data is returned.", Annotations: annotations(true, false, true, false)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionIDInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionStatus(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "browser_session_close", Description: "Close own managed Browser session; free this Browser session's exact shared/isolated admission reservation only after the executor verifies pinned process-group termination. An uncertain cleanup remains reserved and requires recovery.", Annotations: annotations(false, true, false, false)}, func(ctx context.Context, _ *mcpsdk.CallToolRequest, in BrowserSessionIDInput) (*mcpsdk.CallToolResult, executor.Response, error) {
		resp, err := s.browser.SessionClose(ctx, browser.SessionOptions{Workspace: in.Workspace, SessionID: in.SessionID})
		if err != nil {
			return executorTransportErrorResult(err)
		}
		return s.responseResult(resp)
	})
}
