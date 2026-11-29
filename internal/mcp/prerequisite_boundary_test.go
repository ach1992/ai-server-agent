package mcp

import (
	"strings"
	"testing"

	"github.com/ach1992/ai-server-agent/internal/executor"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPPrerequisiteGuidanceReachesStructuredAndTextOnlyClients(t *testing.T) {
	input := executor.Response{
		OK: false, ErrorClass: "dependency", ErrorCode: "service_client_unavailable",
		ReasonCode: "service_client_unavailable", RequestID: "req-prereq-245",
		Error: "sshpass optional native executable unavailable", Output: "native stderr evidence",
		OutputEncoding: "utf-8", BytesSeen: 22, BytesReturned: 22,
	}
	for _, large := range []bool{false, true} {
		source := input
		if large {
			source.Output = strings.Repeat("N", 8192)
			source.BytesSeen = int64(len(source.Output))
			source.BytesReturned = source.BytesSeen
		}
		wire, structured, err := responseResultWithLimit(source, 4096)
		if err != nil || wire == nil || !wire.IsError || len(wire.Content) != 1 {
			t.Fatalf("MCP dependency response failed for large=%t: %+v %v", large, wire, err)
		}
		txt, ok := wire.Content[0].(*mcpsdk.TextContent)
		if !ok {
			t.Fatalf("MCP fallback did not provide text: %T", wire.Content[0])
		}
		if structured.PrerequisiteCode != "service_client_unavailable" ||
			!strings.Contains(structured.OperatorHint, "native client") ||
			structured.Error != source.Error || structured.Output != source.Output ||
			structured.RequestID != source.RequestID || structured.BytesSeen != source.BytesSeen ||
			!strings.Contains(txt.Text, "operator_hint") ||
			!strings.Contains(txt.Text, "prerequisite_code") ||
			!strings.Contains(txt.Text, "req-prereq-245") {
			t.Fatalf("MCP response lost prerequisite or original evidence for large=%t: structured=%+v text=%q", large, structured, txt.Text)
		}
		if large && strings.Contains(txt.Text, source.Output) {
			t.Fatal("large native output should remain in structuredContent, not unbounded text fallback")
		}
	}
}

// The production worker helper emits workspace_sandbox_unavailable with
// ErrorClass=security, not dependency. MCP must keep the security refusal while
// exposing a useful alternative, without bypassing Landlock.
func TestSecurityWorkspacePrerequisiteSurvivesMCPResponse(t *testing.T) {
	in := executor.Response{
		OK: false, ErrorCode: "workspace_sandbox_unavailable",
		ReasonCode: "workspace_sandbox_unavailable", ErrorClass: "security",
		Error: "Landlock ABI unavailable", RequestID: "req-landlock-245",
		Output: "native worker diagnostic", OutputEncoding: "utf-8",
	}
	wire, structured, err := responseResultWithLimit(in, 4096)
	if err != nil || wire == nil || !wire.IsError {
		t.Fatalf("security failure not delivered via MCP: %+v %v", wire, err)
	}
	if structured.ErrorClass != "security" ||
		structured.ErrorCode != "workspace_sandbox_unavailable" ||
		structured.PrerequisiteCode != "workspace_sandbox_unavailable" ||
		!strings.Contains(structured.OperatorHint, "Landlock") ||
		!strings.Contains(structured.OperatorHint, "no bypass") ||
		structured.RequestID != in.RequestID ||
		structured.Error != in.Error || structured.Output != in.Output {
		t.Fatalf("MCP security path changed provider refusal or lost recovery details: %+v", structured)
	}
	text := wire.Content[0].(*mcpsdk.TextContent).Text
	for _, marker := range []string{"req-landlock-245", "operator_hint", "security", "Landlock"} {
		if !strings.Contains(text, marker) {
			t.Fatalf("text-only MCP dropped %q: %s", marker, text)
		}
	}
}

func TestUnsupportedSemanticOperationIsNotAPackagePrerequisite(t *testing.T) {
	in := executor.Response{OK: false, ErrorCode: "code_capability_unsupported",
		ErrorClass: "validation", ReasonCode: "code_capability_unsupported",
		Error: "selected language server lacks this method"}
	wire, structured, err := responseResultWithLimit(in, 4096)
	if err != nil || wire == nil || !wire.IsError ||
		structured.ErrorCode != in.ErrorCode || structured.OperatorHint != "" ||
		structured.PrerequisiteCode != "" || structured.Error != in.Error {
		t.Fatalf("unsupported semantic method was mislabeled as a repairable package: %+v %v", structured, err)
	}
}

// Uncertain native work must retain the exact stable idempotency key in both
// structured and bounded text results; a reconnect must not invent a new ID.
func TestNativeUncertainOperationIdentitySurvivesMCPFallback(t *testing.T) {
	const operationID = "issue245-native-create-recover"
	in := executor.Response{
		OK: false, ErrorCode: "outcome_uncertain", ReasonCode: "outcome_uncertain",
		ErrorClass: "managed", OperationID: operationID, RequestID: "req-native-uncertain",
		Error: "native guest launch was submitted; outcome not yet verified",
	}
	wire, structured, err := responseResultWithLimit(in, 4096)
	if err != nil || wire == nil || !wire.IsError || structured.OperationID != operationID ||
		structured.ErrorCode != in.ErrorCode || structured.RequestID != in.RequestID {
		t.Fatalf("native uncertainty lost recoverable identity: %+v %v", structured, err)
	}
	fallback := wire.Content[0].(*mcpsdk.TextContent).Text
	if !strings.Contains(fallback, operationID) ||
		!strings.Contains(fallback, "operation_id") ||
		!strings.Contains(fallback, "outcome_uncertain") {
		t.Fatalf("text-only MCP client lost safe reconciliation key: %s", fallback)
	}
}

// A confirmed creation can carry a native launch failure advisory without
// changing the successful observation into an MCP error or hiding its JSON.
func TestConfirmedNativeLaunchPrerequisiteSurvivesMCPFallback(t *testing.T) {
	for _, size := range []int{32, 8192} {
		output := `{"status":"created_but_launch_reported_error","output":"` + strings.Repeat("D", size) + `","exit_code":45}`
		input := executor.Response{
			OK: true, Status: "observed", Output: output, OutputEncoding: "json",
			BytesSeen: int64(len(output)), BytesReturned: int64(len(output)),
			PrerequisiteCode: "qemu_spice_option_unavailable",
			OperatorHint:     "Guest creation is confirmed; startup is not established by this result. Do not submit another create. Inspect the existing guest and its UUID before any further action.",
		}
		wire, structured, err := responseResultWithLimit(input, 4096)
		if err != nil || wire == nil || wire.IsError || !structured.OK || structured.Status != input.Status || structured.Output != output || structured.PrerequisiteCode != input.PrerequisiteCode || structured.OperatorHint != input.OperatorHint {
			t.Fatalf("confirmed launch observation lost status or guidance, output size=%d: %v", size, err)
		}
		text := wire.Content[0].(*mcpsdk.TextContent).Text
		for _, marker := range []string{input.PrerequisiteCode, "Do not submit another create", "startup is not established"} {
			if !strings.Contains(text, marker) {
				t.Fatalf("text response lost %q: %s", marker, text)
			}
		}
		if len(text) > 4096 {
			t.Fatalf("text response exceeded budget: %d", len(text))
		}
	}
}
