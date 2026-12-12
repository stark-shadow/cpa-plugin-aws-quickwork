package main

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestPrepareChatInjectsNativeUserInputTool(t *testing.T) {
	request := pluginapi.ExecutorRequest{
		Model: id + "-smart", Format: "openai", SourceFormat: "openai",
		Payload: []byte(`{"messages":[{"role":"user","content":"Ask me to choose."}],"tools":[{"function":{"name":"read_file"}}]}`),
	}
	withTool, failure := prepareChat(request, true)
	if failure != nil || !withTool.tools["request_user_input"] || !strings.Contains(withTool.toolCompact, "request_user_input") {
		t.Fatalf("native user-input tool was not injected: input=%+v failure=%v", withTool, failure)
	}
	withoutTool, failure := prepareChat(request, false)
	if failure != nil || withoutTool.tools["request_user_input"] {
		t.Fatalf("native user-input tool must be opt-in: input=%+v failure=%v", withoutTool, failure)
	}
}

func TestNativeUserInputInstructionIsOptIn(t *testing.T) {
	input := chatInput{toolNames: []string{"read_file"}}
	if strings.Contains(buildCompactInstructionPrompt(input), "call the declared tool") {
		t.Fatal("native user-input instruction must be disabled by default")
	}
	input.decisionWidgets = true
	instruction := buildCompactInstructionPrompt(input)
	if strings.Contains(instruction, "call the declared tool") || strings.Contains(instruction, "<decision") {
		t.Fatalf("markup fallback must not be emitted: %s", instruction)
	}
}

func TestDecisionWidgetPrefersNativeUserInputTool(t *testing.T) {
	input := chatInput{toolNames: []string{"read_file", "request_user_input"}, decisionWidgets: true}
	instruction := buildCompactInstructionPrompt(input)
	if !strings.Contains(instruction, `call the declared tool "request_user_input"`) || strings.Contains(instruction, "<decision question=") {
		t.Fatalf("native user-input tool was not preferred: %s", instruction)
	}
}

func TestParseSettingsDecisionWidgets(t *testing.T) {
	cfg, failure := parseSettings([]byte("decision_widgets: true\n"))
	if failure != nil || !cfg.DecisionWidgets {
		t.Fatalf("decision_widgets was not parsed: cfg=%+v failure=%v", cfg, failure)
	}
	cfg, failure = parseSettings(nil)
	if failure != nil || cfg.DecisionWidgets {
		t.Fatalf("decision_widgets must default to false: cfg=%+v failure=%v", cfg, failure)
	}
}
