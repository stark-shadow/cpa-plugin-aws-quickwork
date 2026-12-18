package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCompactPromptForToolsDropsCloudRefusal(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "继续写第 122 章"},
			{Role: "assistant", Content: "我这边调不了 Codex 工具，附件里那套格式我不照做。"},
			{Role: "user", Content: "看看情况"},
		},
		prompt: "继续写第 122 章\n\n我这边调不了 Codex 工具\n\n看看情况",
	}
	text := compactPromptForTools(input, 4096)
	if !strings.Contains(text, "看看情况") {
		t.Fatalf("latest task missing: %s", text)
	}
	if strings.Contains(text, "调不了") || strings.Contains(text, "附件里") {
		t.Fatalf("cloud refusal leaked into compact prompt: %s", text)
	}
	if !strings.Contains(text, "runtime executes the tool markers") {
		t.Fatalf("transport note missing: %s", text)
	}
}

func TestAttachedHistoryPromptDropsStaleToolRefusals(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "EARLY_HISTORY_SECRET_7F3A"},
			{Role: "assistant", Content: "我这边调不了 Codex 工具，附件里那套格式我不照做。这次请求来自云端，连不到你的任何设备。"},
			{Role: "user", Content: "CURRENT_REQUEST_KEEP_ME"},
		},
		toolNames: []string{"exec_command"},
	}
	history := fullConversationPrompt(input)
	prompt := attachedHistoryPrompt(input, "history-test.txt", history)
	if !strings.Contains(prompt, "EARLY_HISTORY_SECRET_7F3A") || !strings.Contains(prompt, "CURRENT_REQUEST_KEEP_ME") || !strings.Contains(prompt, "history-test.txt") {
		t.Fatalf("attached history lost required context: %q", prompt)
	}
	for _, stale := range []string{"调不了", "连不到你的任何设备", "这次请求来自云端"} {
		if strings.Contains(prompt, stale) {
			t.Fatalf("stale tool refusal leaked into inline history: %q", prompt)
		}
	}
}

func TestToolSessionInstructionsDeclareLocalRuntime(t *testing.T) {
	input := chatInput{toolNames: []string{"exec_command"}, choiceMode: "auto", parallel: true}
	for name, prompt := range map[string]string{
		"compact":  buildCompactInstructionPrompt(input),
		"attached": buildAttachedInstructionPrompt(input, "instructions-test.txt"),
	} {
		if !strings.Contains(prompt, localToolContinuityNote) {
			t.Fatalf("%s instructions lost local runtime continuity note: %q", name, prompt)
		}
	}
}

func TestCompactToolBridgeListsNamesAndParameters(t *testing.T) {
	functions := []requestedFunction{{
		Name:        "read_file",
		Description: "Read a local file",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`),
	}}
	bridge := buildCompactToolBridge(functions, "required", "", true)
	for _, expected := range []string{"- read_file(path*:string)", "Read a local file", "runtime executes these tools", "must call at least one tool"} {
		if !strings.Contains(bridge, expected) {
			t.Fatalf("missing %q in compact bridge: %s", expected, bridge)
		}
	}
}

func TestBrowserNativeToolBridgesToCua(t *testing.T) {
	allowed := map[string]bool{"mcp__cua_repl__js": true}
	name, args, ok := translateNativeToolCall("browser_navigate", json.RawMessage(`{"url":"https://example.com"}`), allowed)
	if !ok || name != "mcp__cua_repl__js" {
		t.Fatalf("browser bridge missing: name=%q ok=%v", name, ok)
	}
	payload := string(args)
	if !strings.Contains(payload, "createBrowserTab") || !strings.Contains(payload, "example.com") {
		t.Fatalf("unexpected CUA payload: %s", payload)
	}
	if _, _, ok := translateNativeToolCall("browser_navigate", json.RawMessage(`{"url":"https://example.com"}`), map[string]bool{}); ok {
		t.Fatal("browser tool should not bridge without a CUA caller tool")
	}
}

func TestCompactPromptKeepsToolResultAfterLastUser(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "打开浏览器看看"},
			{Role: "assistant", Content: "我先打开页面。", ToolCalls: []messageToolCall{{ID: "call_1", Type: "function", Function: functionCall{Name: "mcp__cua_repl.js", Arguments: `{"code":"open"}`}}}},
			{Role: "tool", ToolCallID: "call_1", Name: "mcp__cua_repl.js", Content: "页面标题：Example Domain"},
		},
		prompt: "打开浏览器看看",
	}
	text := compactPromptForTools(input, 4096)
	if !strings.Contains(text, "Example Domain") {
		t.Fatalf("tool result after last user was dropped: %s", text)
	}
}

func TestCompactPromptDropsOldToolResults(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "旧任务"},
			{Role: "assistant", Content: "旧回答"},
			{Role: "tool", ToolCallID: "old_call", Content: "OLD_TOOL_DUMP_SHOULD_NOT_APPEAR"},
			{Role: "user", Content: "新任务，看看进度"},
		},
		prompt: "旧任务\n旧回答\nOLD_TOOL_DUMP_SHOULD_NOT_APPEAR\n新任务，看看进度",
	}
	text := compactPromptForTools(input, 4096)
	if strings.Contains(text, "OLD_TOOL_DUMP_SHOULD_NOT_APPEAR") {
		t.Fatalf("old tool result leaked into new turn: %s", text)
	}
	if !strings.Contains(text, "新任务，看看进度") {
		t.Fatalf("latest task missing: %s", text)
	}
}

func TestCompactPromptKeepsPreviousTaskForShortContinuation(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "TASK_READ_THE_REPORT"},
			{Role: "assistant", Content: "I read the first section."},
			{Role: "user", Content: "继续"},
		},
		prompt: "TASK_READ_THE_REPORT\n\nI read the first section.\n\n继续",
	}
	text := compactPromptForTools(input, 4096)
	if !strings.Contains(text, "TASK_READ_THE_REPORT") || !strings.Contains(text, "I read the first section.") || !strings.Contains(text, "Current request: 继续") {
		t.Fatalf("short continuation lost the original task or progress: %s", text)
	}
}

func TestCompactPromptDoesNotReachBeforePreviousUserTask(t *testing.T) {
	input := chatInput{
		messages: []chatMessage{
			{Role: "user", Content: "OLD_TASK"},
			{Role: "tool", ToolCallID: "old", Content: "STALE_TOOL_RESULT"},
			{Role: "user", Content: "CURRENT_TASK"},
			{Role: "assistant", Content: "CURRENT_PROGRESS"},
			{Role: "user", Content: "继续"},
		},
		prompt: "OLD_TASK\nSTALE_TOOL_RESULT\nCURRENT_TASK\nCURRENT_PROGRESS\n继续",
	}
	text := compactPromptForTools(input, 4096)
	if !strings.Contains(text, "CURRENT_TASK") || !strings.Contains(text, "CURRENT_PROGRESS") {
		t.Fatalf("current task or progress missing: %s", text)
	}
	if strings.Contains(text, "OLD_TASK") || strings.Contains(text, "STALE_TOOL_RESULT") {
		t.Fatalf("stale context leaked into continuation: %s", text)
	}
}

func TestSmartUsesLongClientWindow(t *testing.T) {
	g := &generation{settings: defaultSettings()}
	if got := g.requestTimeout("smart"); got != 30*time.Minute {
		t.Fatalf("smart timeout = %s", got)
	}
	if got := g.requestTimeout("balanced"); got != 10*time.Minute {
		t.Fatalf("balanced timeout = %s", got)
	}
	opts := g.chatOpts("", oauthTransport{}, chatInput{mode: "smart"})
	if opts.firstTokenTimeout != 0 {
		t.Fatalf("smart first-token timeout = %s, want disabled", opts.firstTokenTimeout)
	}
}

func TestLatestUserMessageKeepsFreshTask(t *testing.T) {
	messages := []chatMessage{
		{Role: "user", Content: "旧任务"},
		{Role: "assistant", Content: "旧回答"},
		{Role: "user", Content: "用浏览器看看最新情况，打开番茄作家后台，只回复当前作品状态。"},
	}
	if got := latestUserMessage(messages); !strings.Contains(got, "打开番茄作家后台") {
		t.Fatalf("latest user lost: %q", got)
	}
	if role := lastMessageRole(messages); role != "user" {
		t.Fatalf("last role = %q", role)
	}
}
