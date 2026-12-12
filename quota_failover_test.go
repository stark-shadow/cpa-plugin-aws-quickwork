package main

import (
	"io"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestClassifyUpstreamErrorUsageLimitText(t *testing.T) {
	failure := classifyUpstreamError("", 0, "You've reached your usage limit. Check your profile for details.")
	if failure == nil || failure.Code != pluginabi.ErrorCodeCredentialQuota || !failure.CredentialScoped || failure.HTTPStatus != 429 {
		t.Fatalf("usage limit text was not classified as a credential quota error: %+v", failure)
	}
}

func TestCollectChatDetectsUsageLimitText(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"message_start","payload":{}}`)),
		eventPacket([]byte(`{"type":"text_delta","payload":"You've reached your usage limit. Check your profile for details."}`)),
		eventPacket([]byte(`{"type":"message_complete","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{endOnMessageComplete: true}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool {
		emitted.WriteString(text)
		return true
	}, nil, nil)
	if failure == nil || failure.Code != pluginabi.ErrorCodeCredentialQuota || !failure.CredentialScoped || failure.HTTPStatus != 429 {
		t.Fatalf("quota text was not surfaced as a credential error: result=%+v failure=%+v", result, failure)
	}
	if emitted.Len() != 0 {
		t.Fatalf("quota text leaked to the client: %q", emitted.String())
	}
}

func TestCollectChatFlushesShortNormalText(t *testing.T) {
	frames := [][]byte{
		eventPacket([]byte(`{"type":"text_delta","payload":"OK."}`)),
		eventPacket([]byte(`{"type":"turn_completed","payload":{}}`)),
	}
	index := 0
	var emitted strings.Builder
	result, failure := collectChat(t.Context(), chatInput{}, func() ([]byte, error) {
		if index >= len(frames) {
			return nil, io.EOF
		}
		frame := frames[index]
		index++
		return frame, nil
	}, func(text string) bool {
		emitted.WriteString(text)
		return true
	}, nil, nil)
	if failure != nil || result.Text != "OK." || emitted.String() != "OK." {
		t.Fatalf("short normal text was lost: result=%+v failure=%+v emitted=%q", result, failure, emitted.String())
	}
}

func TestLatestUserHasTrailingToolResult(t *testing.T) {
	if latestUserHasTrailingToolResult([]chatMessage{{Role: "user", Content: "new request"}, {Role: "assistant"}, {Role: "system"}}) {
		t.Fatal("trailing context should not look like a tool-result continuation")
	}
	if !latestUserHasTrailingToolResult([]chatMessage{{Role: "user"}, {Role: "tool"}}) {
		t.Fatal("tool result after the latest user message was missed")
	}
	if !latestUserHasTrailingToolResult([]chatMessage{{Role: "assistant"}}) {
		t.Fatal("messages without a user turn should use compact history")
	}
}

func TestBrowserGuideOnlyDescribesAvailableTools(t *testing.T) {
	if browserToolGuide(map[string]bool{"read_file": true}) != "" {
		t.Fatal("unexpected browser capabilities")
	}
	for _, name := range []string{"mcp__cua_repl__js", "mcp__playwright__browser_navigate"} {
		allowed := map[string]bool{name: true}
		if guide := browserToolGuide(allowed); !strings.Contains(guide, name) || len(allowed) != 1 {
			t.Fatalf("guide=%s tools=%v", guide, allowed)
		}
	}
}
