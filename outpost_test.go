package main

import (
	"context"
	"testing"
)

func TestSwapReusesUnchangedOutpost(t *testing.T) {
	cfg := settings{
		OutpostAuto:   true,
		OutpostBinary: "agent",
		OutpostPort:   8781,
		OutpostName:   "Codex Outpost",
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := &outpostManager{id: "outpost-id"}
	engine := &engine{generation: &generation{settings: cfg, ctx: ctx, cancel: cancel, outpost: manager}}
	changed := cfg
	changed.ThinkingEffort = "high"
	engine.swap(&changed)
	defer engine.stop()
	if engine.generation == nil || engine.generation.outpost != manager {
		t.Fatal("unchanged outpost manager was replaced")
	}
}

func TestOutpostManagerHasStableWorkingSessionID(t *testing.T) {
	first := newOutpostManager("agent", 8781, "Codex Outpost")
	second := newOutpostManager("agent", 8781, "Codex Outpost")
	if first.workingSessionID == "" || second.workingSessionID == "" || first.workingSessionID == second.workingSessionID {
		t.Fatalf("unexpected working session IDs: %q %q", first.workingSessionID, second.workingSessionID)
	}
}

func TestShouldUseOutpostWithCallerBridge(t *testing.T) {
	manager := &outpostManager{id: "outpost-id"}
	if !shouldUseOutpost(manager, chatInput{bridgeActive: true, choiceMode: "auto"}) {
		t.Fatal("caller tool bridge disabled the configured Outpost")
	}
	if !shouldSelectOutpost(chatInput{bridgeActive: true, choiceMode: "required"}) {
		t.Fatal("required tool choice disabled Outpost selection")
	}
	if shouldUseOutpost(manager, chatInput{bridgeActive: true, choiceMode: "none"}) {
		t.Fatal("tool_choice=none enabled Outpost")
	}
	if shouldUseOutpost(manager, chatInput{bridgeActive: true, choiceMode: "function"}) {
		t.Fatal("forced caller function enabled Outpost")
	}
	if shouldUseOutpost(nil, chatInput{bridgeActive: false, choiceMode: "auto"}) {
		t.Fatal("missing Outpost was treated as available")
	}
}

func TestCredentialAWSAccountID(t *testing.T) {
	fromARN := credential{Actor: "arn:aws:quicksight:us-east-1:064718746122:user/default/example@example.com"}
	if got := credentialAWSAccountID(fromARN); got != "064718746122" {
		t.Fatalf("account ID from ARN = %q", got)
	}
	fromField := credential{AWSAccountID: "126082478399", Actor: fromARN.Actor}
	if got := credentialAWSAccountID(fromField); got != "126082478399" {
		t.Fatalf("explicit account ID = %q", got)
	}
}

func TestSelectOutpostForMultipleAccounts(t *testing.T) {
	first := &outpostManager{accountID: "064718746122"}
	second := &outpostManager{accountID: "126082478399"}
	generation := &generation{settings: settings{OutpostAuto: true}, outposts: map[string]*outpostManager{
		"064718746122": first,
		"126082478399": second,
	}}
	for account, want := range map[string]*outpostManager{"064718746122": first, "126082478399": second, "020031320281": nil} {
		if selected := generation.selectOutpost(account); selected != want {
			t.Fatalf("wrong profile for %s: %p", account, selected)
		}
	}
	generation.OutpostAuto = false
	if generation.selectOutpost("064718746122") != nil {
		t.Fatal("disabled Outpost was selected")
	}
}

func TestSelectOutpostLegacyConfiguration(t *testing.T) {
	manager := &outpostManager{accountID: "064718746122"}
	generation := &generation{settings: settings{OutpostAuto: true, OutpostAccountID: "064718746122"}, outpost: manager}
	if generation.selectOutpost("064718746122") != manager || generation.selectOutpost("126082478399") != nil {
		t.Fatal("legacy profile account boundary not respected")
	}
}

func TestEnsureOutpostForInputUsesSelectedManager(t *testing.T) {
	manager := &outpostManager{id: "outpost-id", workingSessionID: "working-session", name: "profile-name"}
	generation := &generation{ctx: context.Background()}
	input := chatInput{outpost: manager}
	if failure := generation.ensureOutpostForInput(t.Context(), &input); failure != nil {
		t.Fatal(failure)
	}
	if input.outpostID != "outpost-id" || input.workingSessionID != "working-session" || input.outpostName != "profile-name" {
		t.Fatalf("unexpected input outpost fields: %+v", input)
	}
}

func TestParseSettingsMultipleOutposts(t *testing.T) {
	raw := []byte("outposts:\n  - account_id: 064718746122\n    root: C:\\Profiles\\one\n    port: 8781\n  - account_id: 126082478399\n    root: C:\\Profiles\\two\n    port: 8782\n")
	cfg, failure := parseSettings(raw)
	if failure != nil || len(cfg.Outposts) != 2 || !cfg.OutpostAuto {
		t.Fatalf("multiple outposts rejected: cfg=%+v failure=%v", cfg, failure)
	}
	if cfg.Outposts[0].AccountID != "064718746122" || cfg.Outposts[1].Port != 8782 || cfg.Outposts[1].Name != "Codex Outpost 126082478399" {
		t.Fatalf("unexpected outpost config: %+v", cfg.Outposts)
	}
	for _, invalid := range []string{
		"outposts:\n  - account_id: 064718746122\n    root: C:\\Profiles\\one\n    port: 8781\n  - account_id: 064718746122\n    root: C:\\Profiles\\two\n    port: 8782\n",
		"outposts:\n  - account_id: 064718746122\n    root: C:\\Profiles\\one\n    port: 8781\n  - account_id: 126082478399\n    root: C:\\Profiles\\two\n    port: 8781\n",
		"outposts:\n  - account_id: 064718746122\n",
	} {
		if _, failure := parseSettings([]byte(invalid)); failure == nil {
			t.Fatalf("invalid outpost config accepted: %s", invalid)
		}
	}
}

func TestSwapReusesMultipleOutposts(t *testing.T) {
	cfg := settings{OutpostAuto: true, OutpostBinary: "agent", Outposts: []outpostConfig{
		{AccountID: "064718746122", Root: `C:\Profiles\one`, Port: 8781, Name: "one"},
		{AccountID: "126082478399", Root: `C:\Profiles\two`, Port: 8782, Name: "two"},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	first := newOutpostManagerForProfile("agent", 8781, "one", `C:\Profiles\one`, "064718746122")
	oldCfg := cfg
	oldCfg.Outposts = cfg.Outposts[:1]
	engine := &engine{generation: &generation{settings: oldCfg, ctx: ctx, cancel: cancel, outposts: map[string]*outpostManager{"064718746122": first}}}
	engine.swap(&cfg)
	defer engine.stop()
	if engine.generation.outposts["064718746122"] != first || engine.generation.outposts["126082478399"] == nil {
		t.Fatal("multiple outpost managers were not reused or created correctly")
	}
}

func TestParseSettingsOutpostAccountID(t *testing.T) {
	cfg, failure := parseSettings([]byte("outpost_account_id: 064718746122\n"))
	if failure != nil || cfg.OutpostAccountID != "064718746122" {
		t.Fatalf("valid account ID rejected: cfg=%+v failure=%v", cfg, failure)
	}
	if _, failure := parseSettings([]byte("outpost_account_id: invalid\n")); failure == nil {
		t.Fatal("invalid account ID accepted")
	}
}

func TestParseSettingsChannel(t *testing.T) {
	for _, channel := range []string{"", "beta", "prod"} {
		cfg, failure := parseSettings([]byte("channel: " + channel + "\n"))
		if failure != nil || cfg.Channel != channel {
			t.Fatalf("channel %q rejected: cfg=%+v failure=%v", channel, cfg, failure)
		}
	}
	if _, failure := parseSettings([]byte("channel: staging\n")); failure == nil {
		t.Fatal("invalid channel accepted")
	}
}
