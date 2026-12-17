package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPToolMetadataFootprint(t *testing.T) {
	cfg := testConfig(t, "bearer")
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "metadata-guidance-test", Version: "v0"}, nil)
	h := ts.Client()
	h.Transport = bearerRoundTripper{base: h.Transport, token: "mcp-token"}
	session, err := client.Connect(context.Background(), &mcpsdk.StreamableClientTransport{Endpoint: ts.URL + cfg.MCPPath, HTTPClient: h}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.ListTools(context.Background(), &mcpsdk.ListToolsParams{})
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		name                                     string
		descriptionBytes, schemaBytes, fullBytes int
	}
	var rows []row
	totalDescription, totalMetadata, totalSchema, totalInput, totalOutput := 0, 0, 0, 0, 0
	for _, tool := range res.Tools {
		full, err := json.Marshal(tool)
		if err != nil {
			t.Fatal(err)
		}
		in, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(tool.OutputSchema)
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(tool.Description) == "" {
			t.Errorf("%s has no tool description", tool.Name)
		}
		// Decision-critical guidance must reach the authenticated client, not
		// merely exist in documentation. Check provenance only where needed.
		switch tool.Name {
		case "start_job":
			for _, cue := range []string{"operation_id", "job_status", "job_output", "readiness"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("start_job missing %q", cue)
				}
			}
			var input struct {
				Properties map[string]struct{ Description string }
			}
			if err := json.Unmarshal(in, &input); err != nil {
				t.Fatal(err)
			}
			for _, cue := range []string{"same request", "same Agent", "same principal", "retained claim", "expiry", "can launch again", "verify effects"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("start_job missing recovery cue %q", cue)
				}
				if !strings.Contains(input.Properties["operation_id"].Description, cue) {
					t.Errorf("start_job.operation_id missing recovery cue %q", cue)
				}
			}
		case "job_output":
			for _, cue := range []string{"bytes_seen/bytes_returned", "current_end", "next_offset", "retention_truncated", "not job completion", "job_status"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("job_output missing %q", cue)
				}
			}
		case "job_status":
			if !strings.Contains(string(out), `"job_state"`) {
				t.Error("job_status output schema missing job_state")
			}
			for _, cue := range []string{"observation success", "job_state", "exit_code=0", "exit_code=-1", "unknown is inconclusive", "artifact_available"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("job_status missing %q", cue)
				}
			}
		case "browser_session_capture", "browser_session_image", "workspace_search", "workspace_apply_edits", "debug_configure", "service_access":
			cues := map[string][]string{
				"browser_session_capture": {"content blocks", "browser_session_image", "structured metadata"},
				"browser_session_image":   {"direct screenshot content is unavailable", "next_offset/EOF"},
				"workspace_search":        {"UTF-8 bytes", "native ast-grep positions", "UTF-16"},
				"workspace_apply_edits":   {"sequentially", "non-overlapping exact matches"},
				"debug_configure":         {"debug_status", "not proof"},
				"service_access":          {"not a provisioned account"},
			}
			for _, cue := range cues[tool.Name] {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("%s missing decision cue %q", tool.Name, cue)
				}
			}
		case "browser_session_credential_login":
			for _, cue := range []string{"Private secret injection", "page evidence may be sensitive", "browser_session_status"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("browser credential guidance missing %q", cue)
				}
			}
		case "terminal_read":
			for _, cue := range []string{"events_only", "Default returns both", "cursor order"} {
				if !strings.Contains(tool.Description, cue) {
					t.Errorf("terminal_read missing guidance %q", cue)
				}
			}
			if !strings.Contains(string(in), `"events_only"`) {
				t.Error("terminal_read compact mode missing from input schema")
			}
		case "code_symbols", "code_diagnostics":
			// Retain the compatible shared schema, but make the cost of the
			// two optional positional fields explicit; do not enforce a
			// cosmetic size threshold or silently reject existing callers.
			var object map[string]json.RawMessage
			var properties map[string]json.RawMessage
			if err := json.Unmarshal(in, &object); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(object["properties"], &properties); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"line", "character"} {
				if !strings.Contains(string(properties[field]), "omit for symbols/diagnostics") {
					t.Errorf("%s.%s lacks document-wide omission guidance", tool.Name, field)
				}
				delete(properties, field)
			}
			compactProperties, err := json.Marshal(properties)
			if err != nil {
				t.Fatal(err)
			}
			object["properties"] = compactProperties
			compact, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("%s input_schema_bytes=%d hypothetical_positionless_bytes=%d", tool.Name, len(in), len(compact))
		case "workspace_transfer":
			if !strings.Contains(tool.Description, "status=preparing") || !strings.Contains(tool.Description, "status=committed") {
				t.Errorf("transfer publication states are unclear")
			}
		}
		if strings.HasPrefix(tool.Name, "debug_") && tool.Name != "debug_launch" && tool.Name != "debug_adapter_status" {
			var input struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
			}
			if err := json.Unmarshal(in, &input); err != nil {
				t.Fatal(err)
			}
			for field, source := range map[string]string{"workspace": "debug_launch", "session_id": "debug_launch", "thread_id": "debug_threads", "frame_id": "debug_stack"} {
				property, present := input.Properties[field]
				if present && !strings.Contains(property.Description, source) {
					t.Errorf("%s.%s missing provenance %q", tool.Name, field, source)
				}
			}
		}
		schema := len(in) + len(out)
		totalInput += len(in)
		totalOutput += len(out)
		rows = append(rows, row{tool.Name, len(tool.Description), schema, len(full)})
		totalDescription += len(tool.Description)
		totalMetadata += len(full)
		totalSchema += schema
	}
	for _, cue := range []string{"error_code/error_class", "output_encoding=json", "isolated profiles for disposable/concurrent tests", "state persists within the session", "shared reuses the profile across sessions", "kind=browser or dap recovers existing"} {
		if !strings.Contains(session.InitializeResult().Instructions, cue) {
			t.Errorf("initialize instructions missing decision cue %q", cue)
		}
	}
	// Representative high-value development capabilities must be findable
	// through real authenticated tools/list as well as initialize instructions.
	// Names and purpose cues are the model-facing route, not mandatory steps.
	routeSignals := map[string]string{
		"repository_discover":    "git repositories",
		"repository_environment": "toolchain",
		"workspace_search":       "search",
		"workspace_apply_edits":  "file edits",
		"workspace_transfer":     "file transfers",
		"code_references":        "symbol references",
		"code_diagnostics":       "source diagnostics",
		"code_project_inspect":   "real Cargo project",
		"debug_adapter_status":   "readiness",
		"debug_launch":           "dap",
		"run_command":            "bash",
		"run_program":            "argv",
		"local_mcp":              "downstream",
		"start_job":              "persistent worker task",
		"terminal_open":          "pty",
		"browser_e2e":            "browser steps",
	}
	seen := make(map[string]bool, len(routeSignals))
	for _, tool := range res.Tools {
		purpose, important := routeSignals[tool.Name]
		if !important {
			continue
		}
		seen[tool.Name] = true
		if !strings.Contains(session.InitializeResult().Instructions, tool.Name) {
			t.Errorf("high-value development tool %q missing from task routes", tool.Name)
		}
		if !strings.Contains(strings.ToLower(tool.Description), strings.ToLower(purpose)) {
			t.Errorf("tool %q lacks useful purpose signal %q in tools/list: %q", tool.Name, purpose, tool.Description)
		}
		if tool.InputSchema == nil {
			t.Errorf("tool %q has no model-visible input schema", tool.Name)
		}
	}
	for name := range routeSignals {
		if !seen[name] {
			t.Errorf("task instructions recommend %q but authenticated tools/list does not advertise it", name)
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].descriptionBytes > rows[j].descriptionBytes })
	// Metadata footprint is observational. Optimize for accurate, useful
	// decisions, not an arbitrary byte/word count; size alone is not a gate.
	// Inventory changes require an explicit count update and current
	// tool-reference contract; installed Stable catalogs remain versioned.
	const expectedCatalogCount = 69
	if len(rows) != expectedCatalogCount {
		t.Fatalf("MCP tools/list count = %d; expected %d (update docs/TOOL-REFERENCE.md on intentional change)", len(rows), expectedCatalogCount)
	}

	t.Logf("TOOLS=%d TOOL_DESC_BYTES=%d TOOL_SCHEMA_BYTES=%d INPUT_BYTES=%d OUTPUT_BYTES=%d TOOL_METADATA_JSON_BYTES=%d INITIALIZE_INSTRUCTIONS_BYTES=%d", len(rows), totalDescription, totalSchema, totalInput, totalOutput, totalMetadata, len(session.InitializeResult().Instructions))
	for i, record := range rows {
		if i >= 5 {
			break
		}
		t.Logf("DESCRIPTION_TOP %s bytes=%d schema=%d full=%d", record.name, record.descriptionBytes, record.schemaBytes, record.fullBytes)
	}
}
