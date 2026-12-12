package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	id             = "aws-quickwork"
	name           = "Amazon QuickWork"
	version        = "0.3.6-test.model-capabilities.117-native-user-input"
	maxRPC         = 16 << 20
	personal       = id + "-personal"
	enterprise     = id + "-enterprise"
	discoveryRoute = "/v0/management/plugins/" + id + "/oauth/discovery"
)

var modes = []string{"smart", "fast", "balanced", "auto"}

type outpostConfig struct {
	AccountID string
	Root      string
	Port      int
	Name      string
}

type settings struct {
	Enabled             bool
	Timeout             time.Duration
	SessionReuse        bool
	SessionTTL          time.Duration
	KeepSessions        bool
	ThinkingEffort      string
	ChatAgentID         string
	Timezone            string
	Locale              string
	OutpostID           string
	WorkingSessionID    string
	ProxyURL            string
	OutpostAuto         bool
	OutpostBinary       string
	OutpostPort         int
	OutpostName         string
	OutpostAccountID    string
	Channel             string
	Outposts            []outpostConfig
	OutpostIdleTimeout  time.Duration
	OutpostStartTimeout time.Duration
	OutpostNodePath     string
	FirstTokenTimeout   time.Duration
	DecisionWidgets     bool
}

func defaultSettings() settings {
	return settings{
		Enabled:             true,
		SessionReuse:        true,
		SessionTTL:          30 * time.Minute,
		KeepSessions:        false,
		Timezone:            "UTC",
		Locale:              "en-US",
		OutpostStartTimeout: 60 * time.Second,
		FirstTokenTimeout:   0,
	}
}

func parseSettings(raw []byte) (settings, *pluginabi.Error) {
	cfg := defaultSettings()
	if len(bytes.TrimSpace(raw)) == 0 {
		return cfg, nil
	}
	var fields struct {
		Enabled             *bool     `yaml:"enabled"`
		Priority            int       `yaml:"priority"`
		Store               yaml.Node `yaml:"store"`
		Timeout             string    `yaml:"request_timeout"`
		SessionReuse        *bool     `yaml:"session_reuse"`
		SessionTTL          string    `yaml:"session_ttl"`
		KeepSessions        *bool     `yaml:"keep_sessions"`
		ThinkingEffort      string    `yaml:"thinking_effort"`
		ChatAgentID         string    `yaml:"chat_agent_id"`
		Timezone            string    `yaml:"timezone"`
		Locale              string    `yaml:"locale"`
		OutpostID           string    `yaml:"outpost_id"`
		WorkingSessionID    string    `yaml:"working_session_id"`
		ProxyURL            string    `yaml:"proxy_url"`
		OutpostAuto         *bool     `yaml:"outpost_auto"`
		OutpostBinary       string    `yaml:"outpost_binary"`
		OutpostPort         int       `yaml:"outpost_port"`
		OutpostName         string    `yaml:"outpost_name"`
		OutpostAccountID    string    `yaml:"outpost_account_id"`
		Channel             string    `yaml:"channel"`
		OutpostIdleTimeout  string    `yaml:"outpost_idle_timeout"`
		OutpostStartTimeout string    `yaml:"outpost_start_timeout"`
		OutpostNodePath     string    `yaml:"outpost_node_path"`
		FirstTokenTimeout   string    `yaml:"first_token_timeout"`
		DecisionWidgets     *bool     `yaml:"decision_widgets"`
		Outposts            []struct {
			AccountID string `yaml:"account_id"`
			Root      string `yaml:"root"`
			Port      int    `yaml:"port"`
			Name      string `yaml:"name"`
		} `yaml:"outposts"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	bad := pluginabi.NewError("invalid_config", "Invalid QuickWork configuration; check field types, timeouts and Outpost settings", 400)
	if err := decoder.Decode(&fields); err != nil {
		if strings.Contains(err.Error(), "field bridge_origins not found") {
			return settings{}, pluginabi.NewError("invalid_config", "Invalid QuickWork config; remove legacy bridge_origins", 400)
		}
		return settings{}, pluginabi.NewError("invalid_config", "Invalid QuickWork YAML: check for unknown fields or an incompatible plugin version", 400)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return settings{}, bad
	}
	if fields.Enabled != nil {
		cfg.Enabled = *fields.Enabled
	}
	if fields.Timeout != "" {
		span, err := time.ParseDuration(strings.TrimSpace(fields.Timeout))
		if err != nil || span < time.Second || span > 30*time.Minute {
			return settings{}, bad
		}
		cfg.Timeout = span
	}
	if fields.SessionReuse != nil {
		cfg.SessionReuse = *fields.SessionReuse
	}
	if fields.SessionTTL != "" {
		span, err := time.ParseDuration(strings.TrimSpace(fields.SessionTTL))
		if err != nil || span < time.Minute || span > 24*time.Hour {
			return settings{}, bad
		}
		cfg.SessionTTL = span
	}
	if fields.KeepSessions != nil {
		cfg.KeepSessions = *fields.KeepSessions
	}
	if fields.DecisionWidgets != nil {
		cfg.DecisionWidgets = *fields.DecisionWidgets
	}
	effort := strings.ToLower(strings.TrimSpace(fields.ThinkingEffort))
	switch effort {
	case "", "off", "low", "medium", "high":
		cfg.ThinkingEffort = effort
	default:
		return settings{}, bad
	}
	cfg.ChatAgentID = strings.TrimSpace(fields.ChatAgentID)
	if tz := strings.TrimSpace(fields.Timezone); tz != "" {
		cfg.Timezone = tz
	}
	if loc := strings.TrimSpace(fields.Locale); loc != "" {
		cfg.Locale = loc
	}
	cfg.OutpostID = strings.TrimSpace(fields.OutpostID)
	cfg.WorkingSessionID = strings.TrimSpace(fields.WorkingSessionID)
	if fields.OutpostAuto != nil {
		cfg.OutpostAuto = *fields.OutpostAuto
	}
	cfg.OutpostBinary = strings.TrimSpace(fields.OutpostBinary)
	cfg.OutpostPort = fields.OutpostPort
	if cfg.OutpostPort == 0 {
		cfg.OutpostPort = 8781
	}
	if cfg.OutpostPort < 1 || cfg.OutpostPort > 65535 {
		return settings{}, bad
	}
	cfg.OutpostName = strings.TrimSpace(fields.OutpostName)
	if cfg.OutpostName == "" {
		cfg.OutpostName = "Codex Outpost"
	}
	cfg.OutpostAccountID = strings.TrimSpace(fields.OutpostAccountID)
	if cfg.OutpostAccountID != "" && !awsAccountIDPattern.MatchString(cfg.OutpostAccountID) {
		return settings{}, bad
	}
	cfg.Channel = strings.ToLower(strings.TrimSpace(fields.Channel))
	if cfg.Channel != "" && cfg.Channel != "beta" && cfg.Channel != "prod" {
		return settings{}, bad
	}
	if value := strings.TrimSpace(fields.OutpostIdleTimeout); value != "" {
		span, err := time.ParseDuration(value)
		if err != nil || span < 0 || span > 24*time.Hour {
			return settings{}, bad
		}
		cfg.OutpostIdleTimeout = span
	}
	if value := strings.TrimSpace(fields.OutpostStartTimeout); value != "" {
		span, err := time.ParseDuration(value)
		if err != nil || span < 5*time.Second || span > 5*time.Minute {
			return settings{}, bad
		}
		cfg.OutpostStartTimeout = span
	}
	cfg.OutpostNodePath = strings.TrimSpace(fields.OutpostNodePath)
	if value := strings.TrimSpace(fields.FirstTokenTimeout); value != "" {
		span, err := time.ParseDuration(value)
		if err != nil || span < 0 || span > 10*time.Minute {
			return settings{}, bad
		}
		cfg.FirstTokenTimeout = span
	}
	seenAccounts := make(map[string]bool)
	seenPorts := make(map[int]bool)
	seenRoots := make(map[string]bool)
	for index, entry := range fields.Outposts {
		accountID := strings.TrimSpace(entry.AccountID)
		root := strings.TrimSpace(entry.Root)
		port := entry.Port
		name := strings.TrimSpace(entry.Name)
		if !awsAccountIDPattern.MatchString(accountID) || root == "" {
			return settings{}, bad
		}
		if port == 0 {
			port = 8781 + index
		}
		if port < 1 || port > 65535 {
			return settings{}, bad
		}
		if name == "" {
			name = "Codex Outpost " + accountID
		}
		root = strings.TrimSuffix(root, `\`)
		normalizedRoot := strings.ToLower(root)
		if seenAccounts[accountID] || seenPorts[port] || seenRoots[normalizedRoot] {
			return settings{}, bad
		}
		seenAccounts[accountID] = true
		seenPorts[port] = true
		seenRoots[normalizedRoot] = true
		cfg.Outposts = append(cfg.Outposts, outpostConfig{AccountID: accountID, Root: root, Port: port, Name: name})
	}
	if fields.OutpostAuto == nil && len(cfg.Outposts) > 0 {
		cfg.OutpostAuto = true
	}
	if proxyRaw := strings.TrimSpace(fields.ProxyURL); proxyRaw != "" {
		if err := validateProxySetting(proxyRaw); err != nil {
			return settings{}, pluginabi.NewError("invalid_config", "Invalid QuickWork proxy_url: "+err.Error(), 400)
		}
		cfg.ProxyURL = proxyRaw
	}
	return cfg, nil
}

type engine struct {
	lifecycle  sync.Mutex
	mu         sync.Mutex
	generation *generation
}

type generation struct {
	settings
	ctx             context.Context
	cancel          context.CancelFunc
	wg              sync.WaitGroup
	flows           sync.Map
	refreshMu       sync.Mutex
	refreshes       map[string]*refreshFlight
	recentRefreshes map[string]recentRefresh
	sessions        *conversationStore
	outpost         *outpostManager
	outposts        map[string]*outpostManager
	sessionMu       sync.Mutex
	wsSessions      map[string]*chatSession
}

func (e *engine) swap(cfg *settings) {
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	e.mu.Lock()
	old := e.generation
	if old != nil && cfg != nil && reflect.DeepEqual(old.settings, *cfg) {
		e.mu.Unlock()
		return
	}
	var reusedOutpost *outpostManager
	if old != nil && cfg != nil && old.outpost != nil && sameOutpostSettings(*cfg, old.settings) {
		reusedOutpost = old.outpost
	}
	reusedOutposts := make(map[string]*outpostManager)
	if old != nil && cfg != nil && cfg.OutpostAuto && sameOutpostSettings(*cfg, old.settings) {
		for _, entry := range cfg.Outposts {
			if manager := old.outposts[entry.AccountID]; manager != nil && sameOutpostProfile(manager, entry, cfg.OutpostBinary) {
				reusedOutposts[entry.AccountID] = manager
			}
		}
	}
	e.generation = nil
	if cfg != nil {
		ctx, cancel := context.WithCancel(context.Background())
		e.generation = &generation{
			settings: *cfg,
			ctx:      ctx,
			cancel:   cancel,
			sessions: newConversationStore(cfg.SessionTTL, 256),
		}
		if cfg.OutpostAuto && len(cfg.Outposts) > 0 {
			e.generation.outposts = make(map[string]*outpostManager, len(cfg.Outposts))
			for _, entry := range cfg.Outposts {
				manager := reusedOutposts[entry.AccountID]
				if manager == nil {
					manager = newOutpostManagerForProfile(cfg.OutpostBinary, entry.Port, entry.Name, entry.Root, entry.AccountID)
					manager.idleTimeout = cfg.OutpostIdleTimeout
					manager.startTimeout = cfg.OutpostStartTimeout
					manager.nodePath = cfg.OutpostNodePath
				}
				e.generation.outposts[entry.AccountID] = manager
			}
		}
		if cfg.OutpostAuto && len(cfg.Outposts) == 0 {
			if reusedOutpost != nil {
				e.generation.outpost = reusedOutpost
			} else {
				e.generation.outpost = newOutpostManager(cfg.OutpostBinary, cfg.OutpostPort, cfg.OutpostName)
				e.generation.outpost.idleTimeout = cfg.OutpostIdleTimeout
				e.generation.outpost.startTimeout = cfg.OutpostStartTimeout
				e.generation.outpost.nodePath = cfg.OutpostNodePath
			}
		}
	}
	e.mu.Unlock()
	if old != nil {
		old.closeChatSessions()
		old.cancel()
		old.wg.Wait()
		if old.outpost != nil && old.outpost != reusedOutpost {
			old.outpost.stop()
		}
		for accountID, manager := range old.outposts {
			if reusedOutposts[accountID] != manager {
				manager.stop()
			}
		}
	}
}

func sameOutpostSettings(current settings, previous settings) bool {
	return current.OutpostAuto == previous.OutpostAuto &&
		current.OutpostAccountID == previous.OutpostAccountID &&
		current.OutpostIdleTimeout == previous.OutpostIdleTimeout &&
		current.OutpostStartTimeout == previous.OutpostStartTimeout &&
		current.OutpostBinary == previous.OutpostBinary &&
		current.OutpostPort == previous.OutpostPort &&
		current.OutpostName == previous.OutpostName &&
		current.OutpostNodePath == previous.OutpostNodePath
}

func sameOutpostProfile(manager *outpostManager, entry outpostConfig, binary string) bool {
	return manager != nil && manager.binary == binary && manager.port == entry.Port && manager.name == entry.Name && manager.root == entry.Root && manager.accountID == entry.AccountID
}

func (e *engine) stop() { e.swap(nil) }

type hostCallback func(string, any) bool
type hostHTTP func(string, pluginapi.HTTPRequest) (pluginapi.HTTPResponse, error)

func decode(raw []byte, value any) *pluginabi.Error {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(raw, value) != nil {
		return pluginabi.NewError("invalid_request", "Invalid QuickWork RPC payload", 400)
	}
	return nil
}

func envelope(value any, failure *pluginabi.Error) []byte {
	if failure == nil {
		result, err := json.Marshal(value)
		if err == nil {
			data, _ := json.Marshal(pluginabi.Envelope{OK: true, Result: result})
			return data
		}
		failure = pluginabi.NewError("internal_error", "QuickWork response encoding failed", 500)
	}
	data, _ := json.Marshal(pluginabi.Envelope{Error: failure})
	return data
}

func models() pluginapi.ModelResponse {
	list := make([]pluginapi.ModelInfo, 0, len(modes))
	for _, mode := range modes {
		model := id + "-" + mode
		list = append(list, pluginapi.ModelInfo{
			ID:                         model,
			Object:                     "model",
			OwnedBy:                    id,
			Type:                       id,
			Name:                       model,
			DisplayName:                name + " (" + mode + ")",
			Description:                "Amazon QuickWork " + mode + " with streaming, image input and caller tools. Large requests are compacted for transport. Reasoning above high maps to high.",
			InputTokenLimit:            1_000_000,
			OutputTokenLimit:           128_000,
			ContextLength:              1_000_000,
			MaxCompletionTokens:        128_000,
			SupportedGenerationMethods: []string{"chat.completions"},
			SupportedParameters:        []string{"messages", "functions", "function_call", "tools", "tool_choice", "parallel_tool_calls", "reasoning_effort", "response_format", "prompt_cache_key", "stream", "stream_options"},
			SupportedInputModalities:   []string{"text", "image"},
			SupportedOutputModalities:  []string{"text"},
			Thinking: &pluginapi.ThinkingSupport{
				Min:            0,
				Max:            1,
				ZeroAllowed:    true,
				DynamicAllowed: true,
				Levels:         []string{"off", "low", "medium", "high", "xhigh", "max", "ultra"},
			},
		})
	}
	return pluginapi.ModelResponse{Provider: id, Models: list}
}

func registration() any {
	return map[string]any{"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{Name: name, Version: version, Author: "stark-shadow", GitHubRepository: "https://github.com/stark-shadow/cpa-plugin-aws-quickwork", Logo: pluginLogoURL, ConfigFields: []pluginapi.ConfigField{
			{Name: "request_timeout", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Total upstream chat deadline (1s to 30m). Empty: smart/auto 30m, fast/balanced 10m."},
			{Name: "session_reuse", Type: pluginapi.ConfigFieldTypeBoolean, Default: true, Description: "Reuse upstream QuickWork threads per account/conversation and send only new messages."},
			{Name: "session_ttl", Type: pluginapi.ConfigFieldTypeString, Default: "30m", Description: "Idle lifetime of in-memory conversation reuse state (1m to 24h)."},
			{Name: "keep_sessions", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Keep upstream sessions when session_reuse is disabled."},
			{Name: "thinking_effort", Type: pluginapi.ConfigFieldTypeEnum, Default: "", EnumValues: []string{"", "off", "low", "medium", "high"}, Description: "Optional upstream thinking effort override."},
			{Name: "chat_agent_id", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional custom QuickWork agent ID for system prompt and tool isolation."},
			{Name: "timezone", Type: pluginapi.ConfigFieldTypeString, Default: "UTC", Description: "User timezone forwarded in user_message."},
			{Name: "locale", Type: pluginapi.ConfigFieldTypeString, Default: "en-US", Description: "User locale forwarded in user_message."},
			{Name: "proxy_url", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional outbound proxy URL (http://, https://, socks5://, socks5h://, or direct)."},
			{Name: "outpost_auto", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Start the local QuickWork Outpost on demand and route device tools through it."},
			{Name: "outpost_binary", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Absolute path to quickwork-agent.exe used for the local Outpost."},
			{Name: "outpost_port", Type: pluginapi.ConfigFieldTypeInteger, Default: 8781, Description: "Local Outpost port used when outposts is empty."},
			{Name: "outpost_name", Type: pluginapi.ConfigFieldTypeString, Default: "Codex Outpost", Description: "Outpost name registered with QuickWork."},
			{Name: "outpost_account_id", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Restrict Outpost routing to this AWS account ID."},
			{Name: "outposts", Type: pluginapi.ConfigFieldTypeArray, Default: []any{}, Description: "Per-account Outpost mappings with account_id, root, port, and name."},
			{Name: "channel", Type: pluginapi.ConfigFieldTypeEnum, Default: "", EnumValues: []string{"", "beta", "prod"}, Description: "QuickWork feature channel sent on WebSocket and HTTP requests."},
			{Name: "outpost_idle_timeout", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Stop the local Outpost after this idle duration (for example 10m); empty disables idle stop."},
			{Name: "outpost_start_timeout", Type: pluginapi.ConfigFieldTypeString, Default: "60s", Description: "Maximum wait for the local Outpost health check (5s to 5m)."},
			{Name: "outpost_node_path", Type: pluginapi.ConfigFieldTypeString, Default: "", Description: "Optional node.exe path for the Outpost browser tool; empty auto-detects the system Node."},
			{Name: "first_token_timeout", Type: pluginapi.ConfigFieldTypeString, Default: "0", Description: "Optional wait for first turn activity (0 disables it; up to 10m)."},
			{Name: "decision_widgets", Type: pluginapi.ConfigFieldTypeBoolean, Default: false, Description: "Ask the model to call the native request_user_input tool for selectable options when the caller provides it."},
		}},
		"capabilities": map[string]any{"auth_provider": true, "model_provider": true, "executor": true, "quota_provider": true, "management_api": true,
			"executor_model_scope": pluginapi.ExecutorModelScopeOAuth, "executor_input_formats": []string{"openai"}, "executor_output_formats": []string{"openai"}},
	}
}

func (e *engine) call(method string, raw []byte, host hostCallback, transport ...hostHTTP) (any, *pluginabi.Error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req struct {
			ConfigYAML    []byte `json:"config_yaml"`
			SchemaVersion uint32 `json:"schema_version"`
		}
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		if req.SchemaVersion < pluginabi.SchemaVersionMultiAuthProviders {
			return nil, pluginabi.NewError("unsupported_schema", "QuickWork requires CPA RPC schema 10 or newer", 400)
		}
		cfg, failure := parseSettings(req.ConfigYAML)
		if failure != nil {
			return nil, failure
		}
		e.swap(&cfg)
		return registration(), nil
	case pluginabi.MethodPluginShutdown, pluginabi.MethodPluginQuiesce:
		e.stop()
		return struct{}{}, nil
	}
	e.mu.Lock()
	run := e.generation
	if run != nil {
		run.wg.Add(1)
	}
	e.mu.Unlock()
	if run == nil {
		return nil, pluginabi.NewError("unavailable", "QuickWork plugin unavailable", 503)
	}
	defer run.wg.Done()
	var sender hostHTTP
	if len(transport) != 0 {
		sender = transport[0]
	}
	var rpc struct {
		CallbackID string `json:"host_callback_id"`
	}
	if failure := decode(raw, &rpc); failure != nil {
		return nil, failure
	}
	authHTTP := oauthTransport{send: sender, callbackID: rpc.CallbackID}
	switch method {
	case pluginabi.MethodAuthIdentifier:
		return map[string]any{"identifier": personal, "identifiers": []string{personal, enterprise}, "credential_providers": []string{id}, "entries": []pluginapi.AuthProviderEntry{
			{Identifier: personal, Name: "QuickWork Personal", Logo: personalLogoURL},
			{Identifier: enterprise, Name: "QuickWork Enterprise (SSO)", Logo: enterpriseLogoURL},
		}}, nil
	case pluginabi.MethodExecutorIdentifier, pluginabi.MethodQuotaIdentifier:
		return map[string]string{"identifier": id}, nil
	case pluginabi.MethodManagementRegister:
		return map[string]any{"routes": []map[string]string{{"method": "POST", "path": discoveryRoute}}, "resources": []map[string]string{{"path": "/omc.json"}, {"path": "/logo.svg"}, {"path": "/personal.svg"}, {"path": "/enterprise.svg"}}}, nil
	case pluginabi.MethodManagementHandle:
		var req pluginapi.ManagementRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		if req.Path == discoveryRoute {
			return run.remoteDiscovery(req, authHTTP), nil
		}
		return publicResource(req), nil
	case pluginabi.MethodAuthParse:
		var req pluginapi.AuthParseRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		return parseAuth(req)
	case pluginabi.MethodAuthLoginStart:
		var req pluginapi.AuthLoginStartRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		return run.startLogin(req)
	case pluginabi.MethodAuthLoginPoll:
		var req pluginapi.AuthLoginPollRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		return run.pollLogin(req, authHTTP)
	case pluginabi.MethodAuthRefresh:
		var req pluginapi.AuthRefreshRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		return run.refresh(req, authHTTP)
	case pluginabi.MethodModelStatic:
		return models(), nil
	case pluginabi.MethodModelForAuth:
		var req pluginapi.AuthModelRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		if _, failure := readCredential(req.AuthProvider, req.StorageJSON); failure != nil {
			return nil, failure
		}
		return models(), nil
	case pluginabi.MethodQuotaDescribe:
		return pluginapi.QuotaDescribeResponse{SupportedProviders: []string{id}, DisplayName: name}, nil
	case pluginabi.MethodQuotaFetch:
		var req pluginapi.QuotaFetchRequest
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		return run.fetchQuota(req, host, authHTTP)
	case pluginabi.MethodExecutorExecute, pluginabi.MethodExecutorExecuteStream:
		var req struct {
			pluginapi.ExecutorRequest
			StreamID string `json:"stream_id"`
		}
		if failure := decode(raw, &req); failure != nil {
			return nil, failure
		}
		if method == pluginabi.MethodExecutorExecuteStream {
			return run.executeStream(req.ExecutorRequest, req.StreamID, host, authHTTP)
		}
		return run.execute(req.ExecutorRequest, host, authHTTP)
	case pluginabi.MethodQuotaReset, pluginabi.MethodExecutorCountTokens, pluginabi.MethodExecutorHTTPRequest:
		return nil, pluginabi.NewError("unsupported_operation", "Operation not supported by QuickWork", 501)
	default:
		return nil, pluginabi.NewError("method_not_found", "Unknown QuickWork plugin method", 404)
	}
}
