package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func collectForkEvents(test *testing.T, input chatInput, events ...string) (chatResult, *pluginabi.Error, string) {
	test.Helper()
	var output strings.Builder
	result, failure := collectChat(test.Context(), input, func() ([]byte, error) {
		if len(events) == 0 {
			return nil, io.EOF
		}
		frame := events[0]
		events = events[1:]
		return []byte(frame), nil
	}, func(text string) bool { output.WriteString(text); return true }, nil, nil)
	return result, failure, output.String()
}

func TestForkBrowserRouting(test *testing.T) {
	for _, variant := range []struct{ label, declarations, request, want string }{
		{"playwright", `[{"function":{"name":"mcp__playwright__browser_navigate"}}]`, "browser_navigate", "mcp__playwright__browser_navigate"},
		{"both", `[{"function":{"name":"mcp__cua_repl__js"}},{"function":{"name":"mcp__playwright__browser_navigate"}}]`, "browser_navigate", "mcp__playwright__browser_navigate"},
		{"explicit caller", `[{"function":{"name":"mcp__cua_repl__js"}},{"function":{"name":"browser_navigate"}}]`, "browser_navigate", "browser_navigate"},
		{"direct click", `[{"function":{"name":"browser_click"}}]`, "browser_click", "browser_click"},
		{"cua only", `[{"function":{"name":"mcp__cua_repl__js"}}]`, "browser_navigate", "mcp__cua_repl__js"},
		{"native playwright", `[{"function":{"name":"mcp__playwright__browser_navigate"}}]`, "mcp__playwright__browser_navigate", "mcp__playwright__browser_navigate"},
	} {
		test.Run(variant.label, func(test *testing.T) {
			input, failure := prepareChat(pluginapi.ExecutorRequest{Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: []byte(`{"messages":[{"role":"user","content":"用浏览器打开 https://example.com"}],"tools":` + variant.declarations + `}`)})
			if failure != nil {
				test.Fatal(failure)
			}
			input.endOnMessageComplete = true
			for _, frame := range []string{
				`{"type":"text_delta","payload":"<client_tool_call>{\"name\":\"` + variant.request + `\",\"arguments\":{\"url\":\"https://example.com\"}}</client_tool_call>"}`,
				`{"type":"tool_call","payload":{"tool_call_id":"browser-1","tool_name":"` + variant.request + `","arguments":{"url":"https://example.com"}}}`,
			} {
				result, failure, text := collectForkEvents(test, input, frame, `{"type":"message_complete","payload":{"continuation_expected":false}}`)
				if failure != nil || text != "" || len(result.Tools) != 1 || result.Tools[0].Function.Name != variant.want || !strings.Contains(result.Tools[0].Function.Arguments, "example.com") {
					test.Fatalf("%s -> %+v, error=%v, emitted=%q", variant.request, result.Tools, failure, text)
				}
			}
		})
	}
}

func TestForkGatewayAcceptsCompatibilityEfforts(test *testing.T) {
	for _, model := range models().Models {
		for _, alias := range []string{"xhigh", "max", "ultra"} {
			if !hasToolName(model.Thinking.Levels, alias) || normalizeReasoningEffort(alias) != "high" {
				test.Errorf("%s not usable through CPA for %s", alias, model.ID)
			}
		}
	}
}

func TestForkNativeContinuationReturnsToCaller(test *testing.T) {
	input := chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, parallel: true, endOnMessageComplete: true}
	result, failure, _ := collectForkEvents(test, input, `{"type":"tool_call","payload":{"tool_call_id":"abc","tool_name":"read_file","arguments":{"path":"test.txt"}}}`, `{"type":"message_complete","payload":{"continuation_expected":true}}`)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].ID != "abc" {
		test.Fatalf("caller and server waiting for one another: %+v %v", result, failure)
	}
}

func TestForkMismatchCannotReplaceNewTask(test *testing.T) {
	previous := []chatMessage{{Role: "user", Content: "OLD_DASHBOARD"}}
	current := []chatMessage{{Role: "user", Content: "OLD_DASHBOARD"}, {Role: "tool", Content: "OLD_RESULT"}, {Role: "user", Content: "Use the new page only.\nReport its actual heading."}, {Role: "assistant", Content: "checking"}, {Role: "tool", ToolCallID: "current", Content: "NEW_RESULT"}}
	prompt := fallbackContinuationPrompt(current, previous)
	if strings.Contains(prompt, "OLD_") || !strings.Contains(prompt, "new page") || !strings.Contains(prompt, "actual heading") || !strings.Contains(prompt, "NEW_RESULT") {
		test.Fatalf("wrong task after prefix mismatch: %q", prompt)
	}
	current = append(current, chatMessage{Role: "user", Content: "<environment_context><cwd>D:\\work</cwd></environment_context>"})
	if !latestUserHasTrailingToolResult(current) || !strings.Contains(latestUserMessage(current), "new page") {
		test.Fatal("environment context incorrectly replaced latest task")
	}
}

func TestForkFallbackContinuationKeepsLatestProgress(test *testing.T) {
	history := []chatMessage{{Role: "user", Content: "ORIGINAL_TASK"}}
	current := []chatMessage{
		{Role: "user", Content: "ORIGINAL_TASK"},
		{Role: "assistant", Content: "LATEST_PROGRESS"},
		{Role: "user", Content: "继续"},
	}
	prompt := fallbackContinuationPrompt(current, history)
	if !strings.Contains(prompt, "ORIGINAL_TASK") || !strings.Contains(prompt, "LATEST_PROGRESS") || !strings.Contains(prompt, "Current request: 继续") {
		test.Fatalf("fallback continuation lost task or progress: %q", prompt)
	}
}

func TestForkCompactKeepsTaskAndLatestEvidence(test *testing.T) {
	messages := []chatMessage{{Role: "user", Content: "Find the heading and do not edit."}}
	for index := range 10 {
		messages = append(messages, chatMessage{Role: "tool", ToolCallID: "id", Content: strings.Repeat("历史", 300) + string(rune('A'+index)) + "-EVIDENCE"})
	}
	prompt := compactPromptForTools(chatInput{messages: messages}, 2048)
	if !utf8.ValidString(prompt) || !strings.Contains(prompt, "do not edit") || !strings.Contains(prompt, "J-EVIDENCE") || len(prompt) > 2048 {
		test.Fatalf("bad compaction len=%d, has task=%t", len(prompt), strings.Contains(prompt, "do not edit"))
	}
}

func TestForkQuotaNoticeIsNotASubstring(test *testing.T) {
	for _, message := range []string{"The error quota exceeded is normal in this test.", "You've reached your usage limit. Check your profile for details. This is an example.", "out of credits", "你可以解释 quota exceeded 吗？"} {
		frame, _ := json.Marshal(map[string]string{"type": "text_delta", "payload": message})
		_, failure, output := collectForkEvents(test, chatInput{}, string(frame), `{"type":"turn_completed"}`)
		if failure != nil || output != message {
			test.Errorf("false quota: %s %v", message, failure)
		}
	}
	_, failure, output := collectForkEvents(test, chatInput{bridgeActive: true}, `{"type":"text_delta","payload":"You've reached your usage limit."}`, `{"type":"text_delta","payload":" Check your profile for details."}`, `{"type":"turn_completed"}`)
	if failure == nil || failure.Code != pluginabi.ErrorCodeCredentialQuota || output != "" || !strings.HasSuffix(failure.Message, "details.") {
		test.Fatalf("split notice: %+v output=%s", failure, output)
	}
}

func TestForkExplicitSettingsAreHonored(test *testing.T) {
	cfg, failure := parseSettings([]byte("request_timeout: 19s\noutpost_auto: false\noutposts:\n  - account_id: '123456789012'\n    root: D:\\profile\n"))
	if failure != nil {
		test.Fatal(failure)
	}
	gen := generation{settings: cfg}
	if cfg.OutpostAuto || gen.requestTimeout("smart") != 19*time.Second {
		test.Fatalf("explicit settings overridden: enabled=%v timeout=%v", cfg.OutpostAuto, gen.requestTimeout("smart"))
	}
}

func TestForkSessionIDRoutingAndNoCrossTalk(test *testing.T) {
	session := newChatSession(&generation{ctx: test.Context()}, "fixture", "", "", "")
	session.ready = true
	first, _ := session.openTurn("one")
	second, _ := session.openTurn("two")
	defer session.fail(io.EOF)
	session.dispatch([]byte(`{"type":"text_delta","payload":{"session_id":"one","delta":"private"}}`), nil)
	session.dispatch([]byte(`{"type":"text_delta","payload":"unattributed"}`), nil)
	session.dispatch([]byte(`{"type":"text_delta","thread_id":"one","payload":{"event_id":"evt-2","delta":"more"}}`), nil)
	if len(first.ch) != 2 || len(second.ch) != 0 || session.lastEventID["one"] != "evt-2" {
		test.Fatalf("queue sizes %d/%d cursors %v", len(first.ch), len(second.ch), session.lastEventID)
	}
}

func TestForkWaiterCloseWhileDispatching(test *testing.T) {
	for range 100 {
		waiter := newSessionWaiter(false)
		var group sync.WaitGroup
		group.Go(func() { waiter.push([]byte("test")) })
		group.Go(func() { waiter.fail(io.EOF) })
		group.Wait()
	}
}

func TestForkCallerToolWithoutTerminalFrame(test *testing.T) {
	input := chatInput{bridgeActive: true, tools: map[string]bool{"mcp__playwright__browser_navigate": true}, endOnMessageComplete: true}
	result, failure, _ := collectForkEvents(test, input, `{"type":"tool_call","payload":{"tool_name":"browser_navigate","tool_call_id":"waits-for-result","arguments":{"url":"https://example.com"}}}`)
	if failure != nil || len(result.NativeToolIDs) != 1 || result.NativeToolIDs[0] != "waits-for-result" {
		test.Fatalf("native handoff was lost: %+v %v", result, failure)
	}
}

func TestForkOnlyDeclaredBrowserActions(test *testing.T) {
	for _, choice := range []string{`"none"`, `{"type":"function","function":{"name":"read_file"}}`, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","function":{"name":"read_file"}}]}`} {
		input, failure := prepareChat(pluginapi.ExecutorRequest{Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: []byte(`{"messages":[{"role":"user","content":"explain browser without opening it"}],"tools":[{"function":{"name":"read_file"}},{"function":{"name":"mcp__playwright__browser_navigate"}}],"tool_choice":` + choice + `}`)})
		if failure != nil || browserToolGuide(input.tools) != "" || strings.Contains(input.toolCompact, "browser_navigate") {
			test.Fatalf("choice=%s: %+v %v", choice, input.tools, failure)
		}
	}
	allowed := map[string]bool{"mcp__playwright__browser_navigate": true, "mcp__cua_repl__js": true}
	for _, address := range []string{"javascript:alert(1)", "file:///private", "https://guest:password@example.com/", "not a URL"} {
		args, _ := json.Marshal(map[string]string{"url": address})
		if _, _, ok := translateNativeToolCall("browser_navigate", args, allowed); ok {
			test.Errorf("accepted unsafe navigation alias %q", address)
		}
	}
	if _, _, ok := translateNativeToolCall("browser_run_js", json.RawMessage(`{"code":"alert(1)"}`), allowed); ok {
		test.Fatal("undeclared action enabled")
	}
}

func TestForkQuotaDoesNotDelayOrdinaryStreaming(test *testing.T) {
	var delta string
	count := 0
	_, failure := collectChat(test.Context(), chatInput{}, func() ([]byte, error) {
		count++
		if count == 1 {
			return []byte(`{"type":"text_delta","payload":"你好"}`), nil
		}
		if delta != "你好" {
			test.Fatal("ordinary text was buffered until completion")
		}
		return []byte(`{"type":"turn_completed"}`), nil
	}, func(value string) bool { delta += value; return true }, nil, nil)
	if failure != nil {
		test.Fatal(failure)
	}
	frame, _ := json.Marshal(map[string]string{"type": "text_delta", "payload": usageLimitNotice})
	_, failure, output := collectForkEvents(test, chatInput{}, string(frame), `{"type":"turn_usage","payload":{"output_tokens":12}}`, `{"type":"turn_completed"}`)
	if failure != nil || output != usageLimitNotice {
		test.Fatalf("metered model answer not a quota notice: %q %v", output, failure)
	}
}

func TestForkSessionErrorsAndBufferedFrames(test *testing.T) {
	session := newChatSession(&generation{ctx: test.Context()}, "fixture", "", "", "")
	session.ready = true
	waiter, _ := session.openTurn("one")
	frame := []byte(`{"type":"text_delta","session_id":"one","event_id":"evt-1","payload":"hello"}`)
	session.dispatch(frame, nil)
	session.dispatch(frame, nil)
	session.dispatch([]byte(`{"type":"error","payload":{"code":"InsufficientCreditsException","message":"out of credits"}}`), nil)
	data, err := waiter.read(test.Context(), session)
	if err != nil || string(data) != string(frame) {
		test.Fatalf("buffer lost: %s %v", data, err)
	}
	_, err = waiter.read(test.Context(), session)
	failure, ok := err.(*pluginabi.Error)
	if !ok || failure.HTTPStatus != 429 || !failure.CredentialScoped {
		test.Fatalf("quota error lost or event duplicated: %v", err)
	}
}

func TestForkTransportErrorIsNotAlwaysTruncation(test *testing.T) {
	for _, sample := range []struct {
		err    error
		status int
	}{{context.DeadlineExceeded, 504}, {context.Canceled, 499}, {&wireError{Code: "ThrottlingException", Message: "busy"}, 429}} {
		_, failure := collectChat(test.Context(), chatInput{}, func() ([]byte, error) { return nil, sample.err }, func(string) bool { return true }, nil, nil)
		if failure == nil || failure.HTTPStatus != sample.status {
			test.Errorf("%v became %+v", sample.err, failure)
		}
	}
}

func TestForkDelegatedTaskSurvivesStaleAttachments(test *testing.T) {
	request := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": []any{map[string]string{"type": "text", "text": strings.Repeat("parent", 10000)}, map[string]string{"type": "image_url", "image_url": "data:image/png;base64,YQ=="}}},
		map[string]string{"role": "user", "content": "<codex_delegation>\n<source_thread_id>test</source_thread_id>\n<input>Read A &amp; B.\nDo not edit.</input>\n</codex_delegation>"},
		map[string]string{"role": "developer", "content": "Use read-only tools."},
	}, "tools": []any{map[string]any{"function": map[string]string{"name": "read_file"}}}}
	encoded, _ := json.Marshal(request)
	input, failure := prepareChat(pluginapi.ExecutorRequest{Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: encoded})
	prompt := compactPromptForTools(input, 2048)
	if failure != nil || len(input.images) != 0 || strings.Contains(prompt, "parent") || !strings.Contains(prompt, "Read A & B.\nDo not edit.") || !strings.Contains(prompt, "Use read-only tools.") {
		test.Fatalf("new task lost or stale attachment: %v, %q", failure, prompt)
	}
}
