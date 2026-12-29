package dap_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pngdeity/mcp-dap-router/internal/protocol/dap"
)

func int32Ptr(v int32) *int32 { return &v }
func boolPtr(v bool) *bool    { return &v }

func TestEvaluateArgumentsPreservesZeroFrameID(t *testing.T) {
	withZero := dap.EvaluateArguments{
		Expression: "x + 1",
		FrameId:    int32Ptr(0),
	}
	b, err := json.Marshal(withZero)
	if err != nil {
		t.Fatalf("marshal with frameId=0: %v", err)
	}
	s := string(b)
	if !strings.Contains(s, `"frameId":0`) {
		t.Fatalf("expected explicit frameId:0 in JSON, got %s", s)
	}

	withoutFrame := dap.EvaluateArguments{
		Expression: "x + 1",
	}
	b2, err := json.Marshal(withoutFrame)
	if err != nil {
		t.Fatalf("marshal without frameId: %v", err)
	}
	if strings.Contains(string(b2), `"frameId"`) {
		t.Fatalf("expected nil frameId to be omitted from JSON, got %s", string(b2))
	}
}

func TestInitializeRequestAndCapabilitiesFields(t *testing.T) {
	req := dap.InitializeRequest{
		Seq:     1,
		Type:    dap.InitializeRequestTypeRequest,
		Command: dap.InitializeRequestCommandInitialize,
		Arguments: dap.InitializeRequestArguments{
			AdapterID:       "gdb",
			LinesStartAt1:   boolPtr(true),
			ColumnsStartAt1: boolPtr(true),
			PathFormat:      "path",
		},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal InitializeRequest: %v", err)
	}
	var got dap.InitializeRequest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal InitializeRequest: %v", err)
	}
	if got.Seq != 1 || got.Arguments.AdapterID != "gdb" {
		t.Fatalf("round-trip mismatch: %+v", got)
	}
	if got.Arguments.LinesStartAt1 == nil || !*got.Arguments.LinesStartAt1 {
		t.Fatalf("expected linesStartAt1=true, got %+v", got.Arguments.LinesStartAt1)
	}

	capsRaw := `{"supportsConfigurationDoneRequest":true,"supportsSetVariable":false,"supportsDisassembleRequest":true}`
	var caps dap.Capabilities
	if err := json.Unmarshal([]byte(capsRaw), &caps); err != nil {
		t.Fatalf("unmarshal Capabilities: %v", err)
	}
	if caps.SupportsConfigurationDoneRequest == nil || !*caps.SupportsConfigurationDoneRequest {
		t.Fatalf("expected SupportsConfigurationDoneRequest=true, got %+v", caps.SupportsConfigurationDoneRequest)
	}
	if caps.SupportsSetVariable == nil || *caps.SupportsSetVariable {
		t.Fatalf("expected SupportsSetVariable=false, got %+v", caps.SupportsSetVariable)
	}
}

func TestCoreTypesAndResponseBodiesRoundTrip(t *testing.T) {
	threadsRaw := `{"seq":2,"type":"response","request_seq":1,"success":true,"command":"threads","body":{"threads":[{"id":1,"name":"main"}]}}`
	var threadsResp dap.ThreadsResponse
	if err := json.Unmarshal([]byte(threadsRaw), &threadsResp); err != nil {
		t.Fatalf("unmarshal ThreadsResponse: %v", err)
	}
	if threadsResp.Seq != 2 || threadsResp.RequestSeq != 1 || len(threadsResp.Body.Threads) != 1 {
		t.Fatalf("unexpected ThreadsResponse: %+v", threadsResp)
	}
	if threadsResp.Body.Threads[0].ID != 1 || threadsResp.Body.Threads[0].Name != "main" {
		t.Fatalf("unexpected Thread: %+v", threadsResp.Body.Threads[0])
	}

	stackRaw := `{"seq":3,"type":"response","request_seq":2,"success":true,"command":"stackTrace","body":{"stackFrames":[{"id":0,"name":"main","line":10,"column":1,"source":{"name":"main.c","path":"/tmp/main.c"}}],"totalFrames":1}}`
	var stackResp dap.StackTraceResponse
	if err := json.Unmarshal([]byte(stackRaw), &stackResp); err != nil {
		t.Fatalf("unmarshal StackTraceResponse: %v", err)
	}
	if len(stackResp.Body.StackFrames) != 1 {
		t.Fatalf("unexpected StackTraceResponse: %+v", stackResp)
	}
	frame := stackResp.Body.StackFrames[0]
	if frame.ID != 0 || frame.Name != "main" || frame.Line != 10 || frame.Source == nil || frame.Source.Path != "/tmp/main.c" {
		t.Fatalf("unexpected StackFrame: %+v", frame)
	}

	varsRaw := `{"seq":4,"type":"response","request_seq":3,"success":true,"command":"variables","body":{"variables":[{"name":"count","value":"42","type":"int","variablesReference":0}]}}`
	var varsResp dap.VariablesResponse
	if err := json.Unmarshal([]byte(varsRaw), &varsResp); err != nil {
		t.Fatalf("unmarshal VariablesResponse: %v", err)
	}
	if len(varsResp.Body.Variables) != 1 || varsResp.Body.Variables[0].Name != "count" {
		t.Fatalf("unexpected VariablesResponse: %+v", varsResp)
	}

	scopesRaw := `{"seq":5,"type":"response","request_seq":4,"success":true,"command":"scopes","body":{"scopes":[{"name":"Locals","variablesReference":7,"expensive":false}]}}`
	var scopesResp dap.ScopesResponse
	if err := json.Unmarshal([]byte(scopesRaw), &scopesResp); err != nil {
		t.Fatalf("unmarshal ScopesResponse: %v", err)
	}
	if len(scopesResp.Body.Scopes) != 1 || scopesResp.Body.Scopes[0].VariablesReference != 7 {
		t.Fatalf("unexpected ScopesResponse: %+v", scopesResp)
	}

	evalRaw := `{"seq":6,"type":"response","request_seq":5,"success":true,"command":"evaluate","body":{"result":"43","type":"int","variablesReference":0}}`
	var evalResp dap.EvaluateResponse
	if err := json.Unmarshal([]byte(evalRaw), &evalResp); err != nil {
		t.Fatalf("unmarshal EvaluateResponse: %v", err)
	}
	if evalResp.Body.Result != "43" || evalResp.Body.VariablesReference != 0 {
		t.Fatalf("unexpected EvaluateResponse: %+v", evalResp)
	}

	bpRaw := `{"seq":7,"type":"response","request_seq":6,"success":true,"command":"setBreakpoints","body":{"breakpoints":[{"id":1,"verified":true,"line":12}]}}`
	var bpResp dap.SetBreakpointsResponse
	if err := json.Unmarshal([]byte(bpRaw), &bpResp); err != nil {
		t.Fatalf("unmarshal SetBreakpointsResponse: %v", err)
	}
	if len(bpResp.Body.Breakpoints) != 1 || !bpResp.Body.Breakpoints[0].Verified {
		t.Fatalf("unexpected SetBreakpointsResponse: %+v", bpResp)
	}
}

func TestLaunchAndAttachArgumentsAcceptArbitraryKeys(t *testing.T) {
	launch := dap.LaunchRequest{
		Seq:     1,
		Type:    dap.LaunchRequestTypeRequest,
		Command: dap.LaunchRequestCommandLaunch,
		Arguments: dap.LaunchRequestArguments{
			"program":                         "/tmp/a.out",
			"stopAtBeginningOfMainSubprogram": true,
			"args":                            []string{"--foo"},
		},
	}
	raw, err := json.Marshal(launch)
	if err != nil {
		t.Fatalf("marshal LaunchRequest: %v", err)
	}
	var got dap.LaunchRequest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal LaunchRequest: %v", err)
	}
	if got.Arguments["program"] != "/tmp/a.out" {
		t.Fatalf("expected program key to round-trip, got %+v", got.Arguments)
	}
	if got.Arguments["stopAtBeginningOfMainSubprogram"] != true {
		t.Fatalf("expected stopAtBeginningOfMainSubprogram=true, got %+v", got.Arguments)
	}
}

func TestInvalidatedEventBodyOpenEnumRoundTrip(t *testing.T) {
	raw := `{"areas":["stacks","variables"],"threadId":1}`
	var body dap.InvalidatedEventBody
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("unmarshal InvalidatedEventBody: %v", err)
	}
	if len(body.Areas) != 2 || body.Areas[0] != dap.InvalidatedAreasStacks || body.Areas[1] != dap.InvalidatedAreasVariables {
		t.Fatalf("unexpected Areas: %+v", body.Areas)
	}
	out, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal InvalidatedEventBody: %v", err)
	}
	if !strings.Contains(string(out), `"stacks"`) || !strings.Contains(string(out), `"variables"`) {
		t.Fatalf("expected enum values preserved in JSON, got %s", out)
	}
}
