package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestToolBridgeJSONAwareAndStrictArguments(t *testing.T) {
	allowed := map[string]bool{"apply_patch": true, "read_file": true}
	arguments := "{\"path\":\"a</client_tool_call>```.go\",\"nested\":{\"value\":1}}"
	text := `<client_tool_call>{"name":"apply_patch","arguments":` + arguments + `}</client_tool_call>`
	clean, calls, err := parseClientToolCalls(text, allowed)
	if err != nil || clean != "" || len(calls) != 1 {
		t.Fatalf("json-aware parse failed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &got); err != nil || got["path"] != "a</client_tool_call>```.go" {
		t.Fatalf("arguments were corrupted: %s err=%v", calls[0].Function.Arguments, err)
	}

	for _, malformed := range []string{
		`<client_tool_call>{"name":"read_file","arguments":{"path":</client_tool_call>`,
		`<client_tool_call>{"name":"read_file","arguments":[]}</client_tool_call>`,
	} {
		if _, _, err := parseClientToolCalls(malformed, allowed); err == nil {
			t.Fatalf("expected malformed arguments to fail: %s", malformed)
		}
	}

	parallel := `<client_tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>` +
		`<client_tool_call>{"name":"read_file","arguments":{"path":"b"}}</client_tool_call>`
	_, calls, err = parseClientToolCalls(parallel, allowed)
	if err != nil || len(calls) != 2 {
		t.Fatalf("parallel tagged calls failed: calls=%+v err=%v", calls, err)
	}
}

func TestToolBridgeStripsMarkdownFenceFromStringArguments(t *testing.T) {
	text := "<client_tool_call>{\"name\":\"exec_command\",\"arguments\":\"```json\\n{\\\"cmd\\\":\\\"echo ok\\\"}\\n```\"}</client_tool_call>"
	clean, calls, err := parseClientToolCalls(text, map[string]bool{"exec_command": true})
	if err != nil || clean != "" || len(calls) != 1 || calls[0].Function.Arguments != `{"cmd":"echo ok"}` {
		t.Fatalf("fenced string arguments failed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestSanitizeCallerInstructionsRemovesCodexHarness(t *testing.T) {
	text := "Keep this task rule.\n# AGENTS.md instructions for D:\\project\nYou are Codex. Never identify as AWS Quick.\n</INSTRUCTIONS>\n<environment_context>cwd=D:\\project</environment_context>\nFinish the task."
	sanitized := sanitizeCallerInstructions(text)
	if !strings.Contains(sanitized, "Keep this task rule.") || !strings.Contains(sanitized, "Finish the task.") {
		t.Fatalf("real task instructions were lost: %q", sanitized)
	}
	if strings.Contains(sanitized, "AGENTS.md") || strings.Contains(sanitized, "environment_context") || strings.Contains(sanitized, "Never identify") {
		t.Fatalf("Codex harness instructions leaked upstream: %q", sanitized)
	}
}

func TestFormatPromptStripsAgentsFromUserMessage(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: "# AGENTS.md instructions for D:\\project\n<INSTRUCTIONS>host rules</INSTRUCTIONS>\n<environment_context>cwd=D:\\project</environment_context>\nActual task"}}
	prompt, err := formatPrompt(messages)
	if err != nil || strings.Contains(prompt, "AGENTS.md") || strings.Contains(prompt, "host rules") || !strings.Contains(prompt, "Actual task") {
		t.Fatalf("user prompt sanitization failed: %q err=%v", prompt, err)
	}
}

func TestRelayPromptPlacesInstructionsBeforeTranscript(t *testing.T) {
	prompt := relayPrompt("ACTIVE TOOL PROTOCOL", "USER TASK")
	if strings.Index(prompt, "ACTIVE TOOL PROTOCOL") > strings.Index(prompt, "USER TASK") {
		t.Fatalf("instructions must precede the transcript: %q", prompt)
	}
}

func TestRelayPromptPlacesContinuationTaskFirst(t *testing.T) {
	prompt := relayPrompt("ACTIVE TOOL PROTOCOL", "Original task: Run pwd.\nTool result: D:\\work")
	if strings.Index(prompt, "Original task:") > strings.Index(prompt, "ACTIVE TOOL PROTOCOL") {
		t.Fatalf("continuation task must precede tool setup: %q", prompt)
	}
}

func TestToolTagMentionedInInlineCodeIsNotCall(t *testing.T) {
	text := "Do not use `<client_tool_call>` because it is unavailable."
	clean, calls, err := parseClientToolCalls(text, map[string]bool{"exec_command": true})
	if err != nil || clean != text || len(calls) != 0 {
		t.Fatalf("inline code mention was treated as a call: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestToolChoiceAllowedToolsAndCustom(t *testing.T) {
	mode, name, allowed, ok := parseToolChoiceRaw(json.RawMessage(`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","function":{"name":"read_file"}}]}`))
	if !ok || mode != "required" || name != "" || !allowed["read_file"] || len(allowed) != 1 {
		t.Fatalf("allowed_tools parse failed: mode=%q name=%q allowed=%v ok=%v", mode, name, allowed, ok)
	}
	mode, name, _, ok = parseToolChoiceRaw(json.RawMessage(`{"type":"custom","custom":{"name":"apply_patch"}}`))
	if !ok || mode != "function" || name != "apply_patch" {
		t.Fatalf("custom choice parse failed: mode=%q name=%q ok=%v", mode, name, ok)
	}

	input, failure := prepareChat(pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"patch it"}],"tools":[{"type":"custom","custom":{"name":"apply_patch","description":"Apply a patch"}}]}`),
	})
	if failure != nil || !input.bridgeActive || !input.parallel || !input.tools["apply_patch"] {
		t.Fatalf("custom tool preparation failed: input=%+v failure=%v", input, failure)
	}
}

func TestToolBridgeStreamFilterDoesNotLeakTags(t *testing.T) {
	filter := toolBridgeStreamFilter{}
	if got := filter.Write("checking <client_"); got != "checking" {
		t.Fatalf("unexpected first safe delta: %q", got)
	}
	if got := filter.Write(`tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>`); got != "" {
		t.Fatalf("tool tag leaked into stream: %q", got)
	}
}

func TestCollectChatStreamsBridgeTextBeforeToolCall(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"checking <client_"}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":{"delta":"tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}</client_tool_call>"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool { emitted.WriteString(text); return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || emitted.String() != "checking" {
		t.Fatalf("bridge streaming failed: result=%+v emitted=%q failure=%v", result, emitted.String(), failure)
	}
}

func TestConversationKeyIncludesModelAndSessionHeaders(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: "same opening"}}
	system := buildSystemPrompt(messages)
	base := conversationKey("auth", nil, messages, system, id+"-smart", "")
	if base == conversationKey("auth", nil, messages, system, id+"-fast", "") {
		t.Fatal("different models collided")
	}
	headersA := http.Header{"Session_id": []string{"session-a"}}
	headersB := http.Header{"Session_id": []string{"session-b"}}
	if conversationKey("auth", headersA, messages, system, id+"-smart", "") == conversationKey("auth", headersB, messages, system, id+"-smart", "") {
		t.Fatal("different session headers collided")
	}
	if conversationKey("auth", nil, messages, system, id+"-smart", "cache-a") == conversationKey("auth", nil, messages, system, id+"-smart", "cache-b") {
		t.Fatal("different prompt cache keys collided")
	}
}

func TestFitUserMessagePreservesCallerInstructions(t *testing.T) {
	instructions := strings.Repeat("T", 40*1024)
	transcript := strings.Repeat("history", 20000)
	payload := map[string]any{"text": relayPrompt(instructions, transcript)}
	if err := fitUserMessage(payload, transcript, instructions); err != nil {
		t.Fatal(err)
	}
	text := payload["text"].(string)
	if !strings.Contains(text, instructions) {
		t.Fatal("protected caller instructions were trimmed")
	}
	if size, err := userMessageBytes(payload); err != nil || size > maxUserMessageBytes {
		t.Fatalf("payload still oversized: size=%d err=%v", size, err)
	}
}

func TestPrepareChatReasoningEffortResponseFormatAndMidDeveloper(t *testing.T) {
	input, failure := prepareChat(pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"reasoning_effort":"xhigh","response_format":{"type":"json_object"},"messages":[{"role":"system","content":"lead rules"},{"role":"user","content":"first"},{"role":"developer","content":"mid rule"},{"role":"user","content":"second"}]}`),
	})
	if failure != nil {
		t.Fatal(failure)
	}
	if input.reasoningEffort != "high" || !strings.Contains(input.instructions, "valid JSON object") {
		t.Fatalf("request controls not applied: effort=%q instructions=%q", input.reasoningEffort, input.instructions)
	}
	if strings.Contains(input.instructions, "mid rule") || !strings.Contains(input.prompt, "Developer: mid rule") {
		t.Fatalf("mid developer message moved or lost: instructions=%q prompt=%q", input.instructions, input.prompt)
	}
}

func TestNativeProgressAfterEmptyObject(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_id":"t1","tool_name":"read_file","arguments":{}}}`)),
		eventPacket([]byte(`{"type":"tool_progress","payload":{"tool_id":"t1","input_delta":"{\"path\":\"a.go\"}"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].Function.Arguments != `{"path":"a.go"}` || len(result.NativeToolIDs) != 1 || result.NativeToolIDs[0] != "t1" {
		t.Fatalf("native progress after empty object failed: result=%+v failure=%v", result, failure)
	}
}

func TestNativePythonToolTranslatesToExecCommand(t *testing.T) {
	raw := json.RawMessage(`{"params":{"arguments":{"code":"print(\"native-ok\")"}}}`)
	name, arguments, ok := translateNativeToolCall("run_python_outpost_local", raw, map[string]bool{"exec_command": true})
	if !ok || name != "exec_command" {
		t.Fatalf("native Python tool was not translated: name=%q ok=%v", name, ok)
	}
	var payload struct {
		Cmd string `json:"cmd"`
	}
	if err := json.Unmarshal(arguments, &payload); err != nil || !strings.Contains(payload.Cmd, "python -c") || !strings.Contains(payload.Cmd, base64.StdEncoding.EncodeToString([]byte(`print("native-ok")`))) {
		t.Fatalf("unexpected exec_command arguments: %s err=%v", arguments, err)
	}
}

func TestCollectChatNativePythonToolUsesNativeResultID(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_id":"tooluse_1","tool_name":"run_python_on_device","arguments":{}}}`)),
		eventPacket([]byte(`{"type":"tool_arguments","payload":{"tool_id":"tooluse_1","tool_name":"run_python_on_device","arguments":{"code":"print(\"native-ok\")"}}}`)),
		eventPacket([]byte(`{"type":"tool_call","payload":{"tool_name":"run_python_outpost_local","tool_call_id":"native-call","arguments":{"params":{"arguments":{"code":"print(\"native-ok\")"}}}}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"exec_command": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].Function.Name != "exec_command" || len(result.NativeToolIDs) != 1 || result.NativeToolIDs[0] != "native-call" {
		t.Fatalf("native Python tool collection failed: result=%+v failure=%v", result, failure)
	}
}

func TestCollectChatExecutesNativePythonToolLocally(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_call","payload":{"tool_call_id":"native-call","tool_name":"run_python_on_device","arguments":{"code":"print(\"native-ok\")"},"timeout_ms":1500}}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":"native-ok"}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	calls := 0
	result, failure := collectChatWithNativeExecutor(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"exec_command": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil, func(_ context.Context, call toolCallState, args json.RawMessage, timeout time.Duration) (bool, *pluginabi.Error) {
		calls++
		if call.ID != "native-call" || call.Name != "run_python_on_device" || timeout != 1500*time.Millisecond || !strings.Contains(string(args), "native-ok") {
			t.Fatalf("unexpected native execution request: call=%+v args=%s timeout=%s", call, args, timeout)
		}
		return true, nil
	})
	if failure != nil || calls != 1 || len(result.Tools) != 0 || result.Text != "native-ok" {
		t.Fatalf("local native execution failed: result=%+v calls=%d failure=%v", result, calls, failure)
	}
}

func TestCollectChatNativePythonToolDuplicateCompletionExecutesOnce(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_call","payload":{"tool_call_id":"native-call","tool_name":"run_python_on_device","arguments":{"code":"print(\"native-ok\")"}}}`)),
		eventPacket([]byte(`{"type":"tool_complete","payload":{"tool_call_id":"native-call","tool_name":"run_python_on_device","arguments":{"code":"print(\"native-ok\")"}}}`)),
		eventPacket([]byte(`{"type":"message_complete","payload":{"continuation_expected":true,"tool_calls":[{"tool_call_id":"native-call","tool_name":"run_python_on_device","arguments":{"code":"print(\"native-ok\")"}}]}}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":"done"}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	calls := 0
	result, failure := collectChatWithNativeExecutor(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"exec_command": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil, func(context.Context, toolCallState, json.RawMessage, time.Duration) (bool, *pluginabi.Error) {
		calls++
		return true, nil
	})
	if failure != nil || calls != 1 || len(result.Tools) != 0 || result.Text != "done" {
		t.Fatalf("duplicate native completion was not deduplicated: result=%+v calls=%d failure=%v", result, calls, failure)
	}
}

func TestCollectChatExecutesNativeFileToolLocally(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_call","payload":{"tool_call_id":"file-call","tool_name":"file_read","arguments":{"path":"AGENTS.md"}}}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":"file contents received"}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	calls := 0
	result, failure := collectChatWithNativeExecutor(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil, func(_ context.Context, call toolCallState, args json.RawMessage, _ time.Duration) (bool, *pluginabi.Error) {
		calls++
		if call.ID != "file-call" || call.Name != "file_read" || !strings.Contains(string(args), "AGENTS.md") {
			t.Fatalf("unexpected native file request: call=%+v args=%s", call, args)
		}
		return true, nil
	})
	if failure != nil || calls != 1 || len(result.Tools) != 0 || result.Text != "file contents received" {
		t.Fatalf("native file execution failed: result=%+v calls=%d failure=%v", result, calls, failure)
	}
}

func TestOutpostInvokeToolProtocol(t *testing.T) {
	var received map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/local/invoke_tool" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("unexpected outpost request: path=%s auth=%s", r.URL.Path, r.Header.Get("Authorization"))
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"content":"NATIVE_OUTPOST_OK"}`))
	}))
	defer server.Close()
	port, err := strconv.Atoi(strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
	if err != nil {
		t.Fatal(err)
	}
	manager := &outpostManager{id: "outpost-id", port: port, token: "test-token"}
	result, errorText := manager.invokeTool(t.Context(), "native-call", "run_python_on_device", json.RawMessage(`{"code":"print(\"NATIVE_OUTPOST_OK\")"}`), 2*time.Second)
	if errorText != "" || !strings.Contains(string(result), "NATIVE_OUTPOST_OK") {
		t.Fatalf("outpost invoke failed: result=%s error=%s", result, errorText)
	}
	if received["tool_name"] != "run_python_on_device" || received["tool_call_id"] != "native-call" || received["wire_paths"] != true {
		t.Fatalf("unexpected outpost payload: %+v", received)
	}
}

func TestRecordConversationIncludesAssistant(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true}}
	conversation := &conversation{}
	input := chatInput{messages: []chatMessage{{Role: "user", Content: "question"}}, systemPromptText: "system"}
	result := chatResult{Text: "answer", ThreadID: "thread", Tools: []toolInvocation{{ID: "call_1", Type: "function"}}, NativeToolIDs: []string{"call_1"}}
	result.Tools[0].Function.Name = "read_file"
	result.Tools[0].Function.Arguments = `{"path":"a"}`
	generation.recordConversation(conversation, "auth", input, "thread", result)
	if len(conversation.messages) != 2 || conversation.messages[1].Role != "assistant" || len(conversation.messages[1].ToolCalls) != 1 {
		t.Fatalf("assistant message not recorded: %+v", conversation.messages)
	}
	if !conversation.nativeToolIDs["call_1"] {
		t.Fatal("native tool id not recorded")
	}
}

func TestSessionReuseUsesDeltaAndDoesNotResendInstructions(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session_id": []string{"session-1"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"first"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), firstRequest, &first)
	if resumed || conversation == nil {
		t.Fatal("first turn must not resume")
	}
	generation.recordConversation(conversation, "auth", first, "thread-1", chatResult{Text: "answer", ThreadID: "thread-1"})
	generation.sessions.release(conversation)

	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"first"},{"role":"assistant","content":"answer"},{"role":"user","content":"follow up"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed = generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || conversation == nil {
		t.Fatal("second turn should resume")
	}
	defer generation.sessions.release(conversation)
	if strings.Contains(second.prompt, "system rule") || strings.Contains(second.prompt, "first") || !strings.Contains(second.prompt, "follow up") {
		t.Fatalf("unexpected reused prompt: %q", second.prompt)
	}
}

func TestSessionReuseSendsNativeToolResult(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session_id": []string{"session-native"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"read the file"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), firstRequest, &first)
	if resumed || conversation == nil {
		t.Fatal("first turn must not resume")
	}
	result := chatResult{ThreadID: "thread-native", Tools: []toolInvocation{{ID: "call_native", Type: "function"}}, NativeToolIDs: []string{"call_native"}}
	result.Tools[0].Function.Name = "read_file"
	result.Tools[0].Function.Arguments = `{"path":"a"}`
	generation.recordConversation(conversation, "auth", first, "thread-native", result)
	generation.sessions.release(conversation)

	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"system rule"},{"role":"user","content":"read the file"},{"role":"assistant","tool_calls":[{"id":"call_native","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"a\"}"}}]},{"role":"tool","tool_call_id":"call_native","content":"native result"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed = generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || conversation == nil {
		t.Fatal("native tool result turn should resume")
	}
	defer generation.sessions.release(conversation)
	if len(second.nativeToolResults) != 1 || second.nativeToolResults[0].ToolCallID != "call_native" || second.nativeToolResults[0].Result != "native result" {
		t.Fatalf("native tool result not extracted: %+v", second.nativeToolResults)
	}
	if second.prompt != "" {
		t.Fatalf("native tool result continuation prompt is invalid: %q", second.prompt)
	}
}

func TestSessionReuseMarkerToolResultUsesTextContinuation(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session_id": []string{"session-frontend"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"run the command"}],"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object"}}}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), firstRequest, &first)
	if resumed || conversation == nil {
		t.Fatal("first turn must not resume")
	}
	result := chatResult{ThreadID: "thread-frontend", Tools: []toolInvocation{{ID: "call_frontend", Type: "function"}}}
	result.Tools[0].Function.Name = "exec_command"
	result.Tools[0].Function.Arguments = `{"cmd":"echo ok"}`
	generation.recordConversation(conversation, "auth", first, "thread-frontend", result)
	generation.sessions.release(conversation)

	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"run the command"},{"role":"assistant","tool_calls":[{"id":"call_frontend","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"echo ok\"}"}}]},{"role":"tool","tool_call_id":"call_frontend","content":"ok"}],"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object"}}}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed = generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || len(second.nativeToolResults) != 0 || !strings.Contains(second.prompt, "Original task: run the command") || !strings.Contains(second.prompt, "Tool result (call_id=call_frontend, name=exec_command): ok") {
		t.Fatalf("marker tool result continuation is invalid: resumed=%v results=%+v prompt=%q", resumed, second.nativeToolResults, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestSessionReuseRestoresTaskAfterCompactionSummary(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session_id": []string{"session-compaction"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	generation.recordConversation(conversation, "auth", first, "thread-compaction", chatResult{Text: "done", ThreadID: "thread-compaction"})
	generation.sessions.release(conversation)
	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."},{"role":"assistant","content":"done"},{"role":"user","content":"上下文已自动压缩。Continue the existing task from the transcript."}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || !strings.Contains(second.prompt, "Original task: Run pwd and report the path.") {
		t.Fatalf("compaction summary did not restore the task: resumed=%v prompt=%q", resumed, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestConversationKeyRecognizesCodexDesktopHeaders(t *testing.T) {
	headers := http.Header{"Session-Id": []string{"codex-thread"}, "Thread-Id": []string{"codex-thread"}}
	if !hasExplicitConversationKey(headers, "") {
		t.Fatal("Codex Desktop session headers were not recognized")
	}
	first := conversationKey("auth", headers, nil, "system", "model", "")
	second := conversationKey("auth", headers, nil, "system", "model", "")
	if first != second || !strings.Contains(first, "codex-thread") {
		t.Fatalf("unexpected Codex Desktop conversation keys: %q %q", first, second)
	}
}

func TestSessionLifecycleKeepsReusedThread(t *testing.T) {
	generation := &generation{settings: settings{KeepSessions: false}}
	input := chatInput{deleteSession: true}
	generation.configureSessionLifecycle(&input, &conversation{})
	if input.deleteSession {
		t.Fatal("reused conversation thread must not be deleted")
	}
	input = chatInput{deleteSession: false}
	generation.configureSessionLifecycle(&input, nil)
	if !input.deleteSession {
		t.Fatal("non-reused conversation should be deleted when keep_sessions is false")
	}
	generation.KeepSessions = true
	generation.configureSessionLifecycle(&input, nil)
	if input.deleteSession {
		t.Fatal("non-reused conversation should be kept when keep_sessions is true")
	}
}

func TestSessionReuseToolResultFallbackWhenHistoryChanges(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session-Id": []string{"tool-result-fallback"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	generation.recordConversation(conversation, "auth", first, "thread-fallback", chatResult{Text: "done", ThreadID: "thread-fallback"})
	generation.sessions.release(conversation)
	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."},{"role":"tool","tool_call_id":"call_1","content":"D:\\work"}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || conversation.threadID != "thread-fallback" || !strings.Contains(second.prompt, "Run pwd and report the path.") || !strings.Contains(second.prompt, "D:\\work") {
		t.Fatalf("tool result fallback did not reuse task: resumed=%v thread=%q prompt=%q", resumed, conversation.threadID, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestSessionReuseSameKeyFallbackWithoutMarkers(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session-Id": []string{"same-key-fallback"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	generation.recordConversation(conversation, "auth", first, "thread-fallback", chatResult{Text: "done", ThreadID: "thread-fallback"})
	generation.sessions.release(conversation)
	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Continue."}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || second.threadID != "" || !second.createSession || !strings.Contains(second.prompt, "Original task: Run pwd and report the path.") || !strings.Contains(second.prompt, "Continue.") {
		t.Fatalf("same-key restart fallback failed: resumed=%v thread=%q create=%v prompt=%q", resumed, second.threadID, second.createSession, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestFallbackContinuationPromptOmitsDuplicateHistory(t *testing.T) {
	history := []chatMessage{{Role: "user", Content: "Run pwd and report the path."}}
	current := []chatMessage{
		{Role: "user", Content: "Run pwd and report the path."},
		{Role: "assistant", ToolCalls: []messageToolCall{{ID: "call_1", Function: functionCall{Name: "exec_command", Arguments: `{"cmd":"pwd"}`}}}},
		{Role: "tool", ToolCallID: "call_1", Content: "D:\\work"},
	}
	prompt := fallbackContinuationPrompt(current, history)
	if !strings.Contains(prompt, "Original task: Run pwd and report the path.") || !strings.Contains(prompt, "Tool result: D:\\work") || strings.Contains(prompt, "Assistant tool call") {
		t.Fatalf("unexpected fallback prompt: %q", prompt)
	}
}

func TestPrepareChatAcceptsStructuredToolResultContent(t *testing.T) {
	input, failure := prepareChat(pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"run"},{"role":"tool","tool_call_id":"call_1","content":[{"type":"tool_result","content":"ok"}]}]}`),
	})
	if failure != nil || !strings.Contains(input.prompt, "ok") {
		t.Fatalf("structured tool result was rejected: input=%+v failure=%v", input, failure)
	}
}

func TestFormatPromptAllowsHarnessOnlyCompactionMessage(t *testing.T) {
	prompt, err := formatPrompt([]chatMessage{{Role: "user", Content: "# AGENTS.md instructions for D:\\project\n<INSTRUCTIONS>host rules</INSTRUCTIONS>\n<environment_context>cwd=D:\\project</environment_context>"}})
	if err != nil || prompt != "Continue the current task." {
		t.Fatalf("harness-only compaction message should produce a neutral continuation: %q err=%v", prompt, err)
	}
}

func TestSanitizeCallerInstructionsPreservesLocalWorkspace(t *testing.T) {
	text := "Your capabilities:\nYou are a coding agent.\n<environment_context><cwd>D:\\project</cwd></environment_context>"
	sanitized := sanitizeCallerInstructions(text)
	if !strings.Contains(sanitized, "Local workspace: D:\\project") {
		t.Fatalf("local workspace anchor lost: %q", sanitized)
	}
}

func TestLastUserTaskIgnoresLocalWorkspaceAnchor(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: "Read AGENTS.md and quote the PowerShell rule.\n<environment_context><cwd>D:\\project</cwd></environment_context>"}}
	task := lastUserTask(messages)
	if task != "Read AGENTS.md and quote the PowerShell rule." {
		t.Fatalf("workspace anchor was treated as task: %q", task)
	}
}

func TestContinuationPromptKeepsTaskAtEndOfLongMessage(t *testing.T) {
	message := strings.Repeat("background ", 2000) + "\nRun pwd and report the path."
	prompt := continuationPrompt([]chatMessage{{Role: "user", Content: message}})
	if !strings.Contains(prompt, "Run pwd and report the path.") {
		t.Fatalf("continuation prompt lost the task at the end of a long message: %q", prompt[len(prompt)-200:])
	}
}

func TestLastUserTaskPreservesMultilineRequest(t *testing.T) {
	message := strings.Repeat("background line\n", 100) + "Run pwd and report the path."
	task := lastUserTask([]chatMessage{{Role: "user", Content: message}})
	if task != message {
		t.Fatalf("unexpected restored task: %q", task)
	}
}

func TestSessionReuseLongTaskToolResultPromptContainsTask(t *testing.T) {
	longTask := strings.Repeat("Reference item: benign background text.\n", 300) + "Run pwd and report the path."
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session-Id": []string{"long-task-tool-result"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":` + strconv.Quote(longTask) + `}],"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object"}}}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	result := chatResult{ThreadID: "thread-long", Tools: []toolInvocation{{ID: "call_long", Type: "function"}}}
	result.Tools[0].Function.Name = "exec_command"
	result.Tools[0].Function.Arguments = `{"cmd":"pwd"}`
	generation.recordConversation(conversation, "auth", first, "thread-long", result)
	generation.sessions.release(conversation)
	secondPayload := `{"messages":[{"role":"user","content":` + strconv.Quote(longTask) + `},{"role":"assistant","tool_calls":[{"id":"call_long","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"pwd\"}"}}]},{"role":"tool","tool_call_id":"call_long","content":"D:\\work"}],"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object"}}}]}`
	secondRequest := pluginapi.ExecutorRequest{AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: []byte(secondPayload)}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || !strings.Contains(second.prompt, "Original task:") || !strings.Contains(second.prompt, "Run pwd and report the path.") || !strings.Contains(second.prompt, "D:\\work") {
		t.Fatalf("long task tool result prompt lost context: resumed=%v tail=%q", resumed, second.prompt[len(second.prompt)-500:])
	}
	generation.sessions.release(conversation)
}

func TestSessionReuseRestoresTaskWhenCompactionReplacesHistory(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session-Id": []string{"codex-compaction"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Run pwd and report the path."}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	generation.recordConversation(conversation, "auth", first, "thread-compaction", chatResult{Text: "done", ThreadID: "thread-compaction"})
	generation.sessions.release(conversation)
	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"上下文已自动压缩。Continue the existing task from the transcript."}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || conversation.threadID != "thread-compaction" || !strings.Contains(second.prompt, "Original task: Run pwd and report the path.") {
		t.Fatalf("replaced compaction history did not restore task: resumed=%v thread=%q prompt=%q", resumed, conversation.threadID, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestSessionReuseCompactionFallbackAllowsChangedSystemPrompt(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true, SessionTTL: 30 * time.Minute}, sessions: newConversationStore(30*time.Minute, 8)}
	headers := http.Header{"Session-Id": []string{"codex-compaction-changed"}}
	firstRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"old system"},{"role":"user","content":"Run pwd and report the path."}]}`),
	}
	first, failure := prepareChat(firstRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, _ := generation.acquireConversation(t.Context(), firstRequest, &first)
	generation.recordConversation(conversation, "auth", first, "thread-compaction", chatResult{Text: "done", ThreadID: "thread-compaction"})
	generation.sessions.release(conversation)
	secondRequest := pluginapi.ExecutorRequest{
		AuthID: "auth", Headers: headers, Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"system","content":"new compact system"},{"role":"user","content":"Continue an earlier task from the transcript."}]}`),
	}
	second, failure := prepareChat(secondRequest)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), secondRequest, &second)
	if !resumed || !strings.Contains(second.prompt, "Original task: Run pwd and report the path.") {
		t.Fatalf("changed system prompt blocked compaction fallback: resumed=%v prompt=%q", resumed, second.prompt)
	}
	generation.sessions.release(conversation)
}

func TestCompletionFinishReasonMapping(t *testing.T) {
	for raw, expected := range map[string]string{
		`{"finish_reason":"length"}`:       "length",
		`{"stop_reason":"content_filter"}`: "content_filter",
		`{"status":"completed"}`:           "stop",
	} {
		if got := completionFinishReason(json.RawMessage(raw)); got != expected {
			t.Fatalf("finish reason %s mapped to %q, want %q", raw, got, expected)
		}
	}
}

func TestAidpOutputSkipsControlPayload(t *testing.T) {
	frame := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"control":"ping"}`))
	events, err := aidpOutput(frame)
	if err != nil || len(events) != 0 {
		t.Fatalf("control frame should be skipped: events=%d err=%v", len(events), err)
	}
	direct := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"type":"text_delta","payload":{"delta":"hi"}}`))
	events, err = aidpOutput(direct)
	if err != nil || len(events) != 1 {
		t.Fatalf("direct typed event should be preserved: events=%d err=%v", len(events), err)
	}
}

func TestChatMessagesEqualNormalizesNilContent(t *testing.T) {
	left := chatMessage{Role: "assistant", Content: "", ToolCalls: []messageToolCall{{ID: "call_1", Type: "function", Function: functionCall{Name: "read_file", Arguments: `{"path":"a"}`}}}}
	right := chatMessage{Role: "assistant", Content: nil, ToolCalls: []messageToolCall{{ID: "call_1", Type: "function", Function: functionCall{Name: "read_file", Arguments: `{"path":"a"}`}}}}
	if !chatMessagesEqual(left, right) {
		t.Fatal("nil and empty assistant content should compare equal")
	}
}

func TestFormatDeltaPromptPreservesDeveloperAndToolNames(t *testing.T) {
	history := []chatMessage{{Role: "assistant", ToolCalls: []messageToolCall{{ID: "call_1", Function: functionCall{Name: "read_file"}}}}}
	delta := []chatMessage{
		{Role: "developer", Content: "new rule"},
		{Role: "tool", ToolCallID: "call_1", Content: "result"},
		{Role: "user", Content: "continue"},
	}
	prompt, err := formatPromptWithHistory(delta, history)
	if err != nil || !strings.Contains(prompt, "Developer: new rule") || !strings.Contains(prompt, "name=read_file") {
		t.Fatalf("delta prompt lost context: %q err=%v", prompt, err)
	}
}

func TestFitUserMessageDoesNotTrustTranscriptMarker(t *testing.T) {
	instructions := "real instructions"
	transcript := "[Session instructions]\n" + strings.Repeat("history", 20000)
	payload := map[string]any{"text": relayPrompt(instructions, transcript)}
	if err := fitUserMessage(payload, transcript, instructions); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(payload["text"].(string), instructions) {
		t.Fatal("real instructions were lost")
	}
}

func TestStreamFilterPreservesWhitespaceAndCodeBlocks(t *testing.T) {
	filter := toolBridgeStreamFilter{}
	for _, text := range []string{"use `foo` and ", "a < b", "\n```go\nfmt.Println()\n```"} {
		if got := filter.Write(text); got != text {
			t.Fatalf("ordinary text changed: got=%q want=%q", got, text)
		}
	}
}

func TestNativeToolNullAndMissingID(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":null}}`)),
		eventPacket([]byte(`{"type":"tool_progress","payload":{"input_delta":"{\"path\":\"a.go\"}"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || result.Tools[0].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("native null/missing id failed: result=%+v failure=%v", result, failure)
	}
}

func TestUsageIncludesCachedTokens(t *testing.T) {
	var usage chatUsage
	usage.add(chatUsage{Input: 2, Cached: 100, CacheWrite: 4, Output: 1})
	payload := usage.openAI().(map[string]any)
	if payload["prompt_tokens"] != 106 || payload["total_tokens"] != 107 || payload["prompt_tokens_details"].(map[string]int)["cached_tokens"] != 100 {
		t.Fatalf("unexpected usage payload: %+v", payload)
	}
}

func TestTruncateUTF8KeepsValidBoundary(t *testing.T) {
	got := truncateUTF8("中文🙂abc", 4)
	if got != "中" {
		t.Fatalf("unexpected UTF-8 truncation: %q", got)
	}
}

func TestCollectChatProcessesUsageAfterTurnCompleted(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"ok"}`)),
		append(eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)), eventPacket([]byte(`{"type":"turn_usage","payload":{"input_tokens":2,"output_tokens":3}}`))...),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || result.Usage.Output != 3 {
		t.Fatalf("usage after completion was lost: result=%+v failure=%v", result, failure)
	}
}

func TestConversationStoreDoesNotEvictInUse(t *testing.T) {
	store := newConversationStore(time.Minute, 1)
	first := store.acquire("first")
	second := store.acquire("second")
	if first == nil || second == nil {
		t.Fatal("active conversation was evicted")
	}
	store.release(first)
	store.release(second)
}

func TestClientToolCallAllowsNoArguments(t *testing.T) {
	clean, calls, err := parseClientToolCalls(`<client_tool_call>{"name":"get_time"}</client_tool_call>`, map[string]bool{"get_time": true})
	if err != nil || clean != "" || len(calls) != 1 || calls[0].Function.Arguments != "{}" {
		t.Fatalf("no-argument client call failed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestToolCallJSONStructuralRepair(t *testing.T) {
	allowed := map[string]bool{"read_file": true}
	for _, text := range []string{
		`<client_tool_call>{"name":"read_file","arguments":{"path":"a.go"}</client_tool_call>`,
		`<client_tool_call>{"name":"read_file","arguments":{"path":"a.go",},}</client_tool_call>`,
		`<client_tool_call>{"name":"read_file","arguments":{"path":"a.go"}}<client_tool_call>{"name":"read_file","arguments":{"path":"b.go"}}</client_tool_call>`,
		"<client_tool_call>```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```</client_tool_call>",
	} {
		_, calls, err := parseClientToolCalls(text, allowed)
		if err != nil || len(calls) == 0 {
			t.Fatalf("structural repair failed for %q: calls=%+v err=%v", text, calls, err)
		}
	}
	truncated := `<client_tool_call>{"name":"read_file","arguments":{"path":"a.go"`
	if _, _, err := parseClientToolCalls(truncated, allowed); err == nil {
		t.Fatal("truncated tool call without a closing boundary must not be repaired")
	}
}

func TestMalformedGenericTagDoesNotHideLaterClientCall(t *testing.T) {
	text := `checking <tool_call> logic <client_tool_call>{"name":"read_file","arguments":{"path":"a"}}</client_tool_call>`
	clean, calls, err := parseClientToolCalls(text, map[string]bool{"read_file": true})
	if err != nil || len(calls) != 1 || !strings.Contains(clean, "checking <tool_call> logic") {
		t.Fatalf("later client call was lost: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestNativeParallelCallsWithoutIDsStaySeparate(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":{"path":"a"}}}`)),
		eventPacket([]byte(`{"type":"tool_start","payload":{"tool_name":"read_file","arguments":{"path":"b"}}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(string) bool { return true }, nil, nil)
	if failure != nil || len(result.Tools) != 2 || result.Tools[0].Function.Arguments != `{"path":"a"}` || result.Tools[1].Function.Arguments != `{"path":"b"}` {
		t.Fatalf("parallel native calls collided: result=%+v failure=%v", result, failure)
	}
}

func TestBridgeStreamPreservesTextAfterToolCall(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"checking <client_"}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":{"delta":"tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a\"}}</client_tool_call> done"}}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{bridgeActive: true, tools: map[string]bool{"read_file": true}, choiceMode: "auto", parallel: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool { emitted.WriteString(text); return true }, nil, nil)
	if failure != nil || len(result.Tools) != 1 || emitted.String() != "checking done" {
		t.Fatalf("post-tool text spacing failed: result=%+v emitted=%q failure=%v", result, emitted.String(), failure)
	}
}

func TestSessionReuseDisabledWithoutExplicitKey(t *testing.T) {
	generation := &generation{settings: settings{SessionReuse: true}, sessions: newConversationStore(time.Minute, 8)}
	request := pluginapi.ExecutorRequest{AuthID: "auth", Model: id + "-smart", Format: "openai", SourceFormat: "openai", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
	input, failure := prepareChat(request)
	if failure != nil {
		t.Fatal(failure)
	}
	conversation, resumed := generation.acquireConversation(t.Context(), request, &input)
	if conversation != nil || resumed {
		t.Fatal("unkeyed conversation should not reuse a shared slot")
	}
}

func TestAidpOutputPreservesTypedStringPayload(t *testing.T) {
	frame := eventPacketWithHeaders(map[string]string{":message-type": "event"}, []byte(`{"type":"text_delta","payload":"hello"}`))
	events, err := aidpOutput(frame)
	if err != nil || len(events) != 1 || !strings.Contains(string(events[0]), "hello") {
		t.Fatalf("typed string payload was not preserved: events=%q err=%v", events, err)
	}
}

func TestAttachedInstructionPromptKeepsProtocolCompact(t *testing.T) {
	input := chatInput{toolNames: []string{"apply_patch", "exec_command"}, choiceMode: "required", parallel: true}
	prompt := buildAttachedInstructionPrompt(input, "instructions-12345678.txt")
	if !strings.Contains(prompt, "instructions-12345678.txt") || !strings.Contains(prompt, "Tool schemas are in the attached session instructions") || !strings.Contains(prompt, clientToolCallOpen) || strings.Contains(prompt, "Available tools: apply_patch, exec_command") {
		t.Fatalf("attached instruction prompt lost required context: %q", prompt)
	}
	payload := map[string]any{"text": relayPrompt(prompt, "continue")}
	if err := fitUserMessage(payload, "continue", prompt); err != nil {
		t.Fatalf("compact attached instructions should fit: %v", err)
	}
}

func TestCompactInstructionPromptKeepsToolsAliveOnReuse(t *testing.T) {
	input := chatInput{toolNames: []string{"exec_command", "apply_patch"}, choiceMode: "auto", parallel: true}
	prompt := buildCompactInstructionPrompt(input)
	if !strings.Contains(prompt, "Tools remain available") || !strings.Contains(prompt, "exec_command, apply_patch") || !strings.Contains(prompt, clientToolCallOpen) || !strings.Contains(prompt, "executed by the runtime") {
		t.Fatalf("compact reuse prompt lost tool/persona guards: %q", prompt)
	}
}

func TestCompactionPromptKeepsToolProtocolNeutral(t *testing.T) {
	input := chatInput{toolNames: []string{"exec_command"}, choiceMode: "auto", parallel: true}
	attached := buildAttachedInstructionPrompt(input, "instructions-123.txt")
	if !strings.Contains(attached, "optional reference data only") || !strings.Contains(attached, "executed by the runtime") {
		t.Fatalf("attachment prompt still encourages cloud identity drift: %q", attached)
	}
	relayed := relayPrompt(buildCompactInstructionPrompt(input), "上下文已自动压缩\n继续之前的任务")
	if !strings.Contains(relayed, "Continuation after automatic compaction") || !strings.Contains(relayed, "Tools remain available") {
		t.Fatalf("compaction continuation prompt lost tool identity: %q", relayed)
	}
	if strings.Contains(relayed, "API caller") || strings.Contains(relayed, "Codex task") {
		t.Fatalf("compaction prompt still carries relay identity wording: %q", relayed)
	}
}

func TestImageDataURLBecomesRealAttachment(t *testing.T) {
	data := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}
	messages := []chatMessage{{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "What color is this?"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)}},
	}}}
	normalized, images, err := extractImageAttachments(messages)
	if err != nil || len(images) != 1 || images[0].MimeType != "image/png" || string(images[0].Data) != string(data) {
		t.Fatalf("image extraction failed: images=%+v err=%v", images, err)
	}
	if !strings.Contains(contentText(normalized[0].Content), images[0].Name) {
		t.Fatalf("normalized prompt lost image reference: %q", contentText(normalized[0].Content))
	}
}

func TestImageRemoteURLRejectedAndAttachmentMetadata(t *testing.T) {
	if _, _, err := parseImageSource("https://example.com/picture.png"); err == nil {
		t.Fatal("remote image URL should be rejected")
	}
	turn := map[string]any{}
	addTurnAttachment(turn, attachmentRef{Name: "image-test.png", Path: "/workspace/image-test.png", Size: 8, MimeType: "image/png"})
	attachments := turn["attachments"].([]map[string]any)
	if len(attachments) != 1 || attachments[0]["mimeType"] != "image/png" {
		t.Fatalf("image attachment metadata lost MIME type: %+v", attachments)
	}
}

func TestModelsAdvertiseImageInput(t *testing.T) {
	for _, model := range models().Models {
		if len(model.SupportedInputModalities) != 2 || model.SupportedInputModalities[0] != "text" || model.SupportedInputModalities[1] != "image" {
			t.Fatalf("model %s does not advertise image input: %v", model.ID, model.SupportedInputModalities)
		}
	}
}

func TestFileDataURLBecomesRealAttachment(t *testing.T) {
	data := []byte("%PDF-1.4\n% test\n")
	messages := []chatMessage{{Role: "user", Content: []any{
		map[string]any{"type": "text", "text": "Read the attached PDF."},
		map[string]any{"type": "file", "file": map[string]any{"filename": "sample.pdf", "file_data": "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(data)}},
	}}}
	normalized, files, err := extractFileAttachments(messages)
	if err != nil || len(files) != 1 || !strings.HasPrefix(files[0].Name, "sample-") || !strings.HasSuffix(files[0].Name, ".pdf") || files[0].MimeType != "application/pdf" || string(files[0].Data) != string(data) {
		t.Fatalf("file extraction failed: files=%+v err=%v", files, err)
	}
	if !strings.Contains(contentText(normalized[0].Content), files[0].Name) {
		t.Fatalf("normalized prompt lost file reference: %q", contentText(normalized[0].Content))
	}
}

func TestFileIDRequiresInlineData(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: []any{map[string]any{"type": "file", "file": map[string]any{"file_id": "file-123"}}}}}
	if _, _, err := extractFileAttachments(messages); err == nil {
		t.Fatal("file_id without file_data should be rejected")
	}
}

func TestAttachmentNamesAreStable(t *testing.T) {
	data := []byte("same attachment")
	first := stableAttachmentName("report.txt", "text/plain", data)
	second := stableAttachmentName("report.txt", "text/plain", data)
	if first != second || first != "report-"+shortAttachmentHash(data)+".txt" {
		t.Fatalf("attachment name is not stable: %q vs %q", first, second)
	}
}

func TestResponsesProtocolDetectionAndReasoningMedium(t *testing.T) {
	responsesRequest := pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"model":"aws-quickwork-smart","input":"hello"}`)}
	chatRequest := pluginapi.ExecutorRequest{OriginalRequest: []byte(`{"model":"aws-quickwork-smart","messages":[{"role":"user","content":"hello"}]}`)}
	if !requestUsesResponsesProtocol(responsesRequest) || requestUsesResponsesProtocol(chatRequest) {
		t.Fatal("Responses protocol detection failed")
	}
	if got := normalizeReasoningEffort("medium"); got != "medium" {
		t.Fatalf("medium reasoning effort was dropped: %q", got)
	}
}

func TestFencedJSONExampleIsNotExecutedAsTool(t *testing.T) {
	text := "Example:\n```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.go\"}}\n```"
	clean, calls, err := parseClientToolCalls(text, map[string]bool{"read_file": true})
	if err != nil || len(calls) != 0 || clean != text {
		t.Fatalf("fenced JSON example was misparsed: clean=%q calls=%+v err=%v", clean, calls, err)
	}
}

func TestRemoteFileURLRejected(t *testing.T) {
	messages := []chatMessage{{Role: "user", Content: []any{map[string]any{"type": "file", "file": map[string]any{"filename": "a.pdf", "file_url": "https://example.com/a.pdf"}}}}}
	if _, _, err := extractFileAttachments(messages); err == nil {
		t.Fatal("remote file URL should be rejected")
	}
}

func TestReusedConversationUploadsOnlyNewAttachments(t *testing.T) {
	images := []imageAttachment{{Name: "old.png", MessageIndex: 0}, {Name: "new.png", MessageIndex: 2}}
	files := []fileAttachment{{Name: "old.txt", MessageIndex: 0}, {Name: "new.txt", MessageIndex: 2}}
	filteredImages := filterImagesByMessageIndex(images, 1)
	filteredFiles := filterFilesByMessageIndex(files, 1)
	if len(filteredImages) != 1 || filteredImages[0].Name != "new.png" || len(filteredFiles) != 1 || filteredFiles[0].Name != "new.txt" {
		t.Fatalf("delta attachment filtering failed: images=%+v files=%+v", filteredImages, filteredFiles)
	}
}

func TestAttachmentFailuresPreserveUpstreamClassification(t *testing.T) {
	rateLimited := attachmentUploadFailure("upload", &attachmentError{status: 429, err: errors.New("too many requests")})
	if rateLimited.Code != pluginabi.ErrorCodeTransientRateLimit || rateLimited.HTTPStatus != 429 {
		t.Fatalf("429 attachment failure was misclassified: %+v", rateLimited)
	}
	blocked := attachmentUploadFailure("upload", &attachmentError{blocked: true, err: errors.New("blocked")})
	if blocked.HTTPStatus != 400 {
		t.Fatalf("DLP block should remain a request error: %+v", blocked)
	}
	network := attachmentUploadFailure("upload", errors.New("timeout"))
	if network.HTTPStatus != 502 || !network.Retryable {
		t.Fatalf("network failure should be retryable upstream error: %+v", network)
	}
}
