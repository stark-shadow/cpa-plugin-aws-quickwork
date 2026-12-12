package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

var outpostIDPattern = regexp.MustCompile(`putOutpost: outpost=([0-9a-fA-F-]{36})`)

const maxOutpostToolResultBytes = 60_000

type outpostManager struct {
	mu               sync.Mutex
	binary           string
	port             int
	name             string
	root             string
	accountID        string
	token            string
	cmd              *exec.Cmd
	exited           chan struct{}
	id               string
	log              string
	workingSessionID string
	idleTimeout      time.Duration
	startTimeout     time.Duration
	nodePath         string
	lastUsed         time.Time
	active           int
	idleTimer        *time.Timer
	home             string
}

func newOutpostManager(binary string, port int, name string) *outpostManager {
	return &outpostManager{binary: binary, port: port, name: name, workingSessionID: uid()}
}

func newOutpostManagerForProfile(binary string, port int, name, root, accountID string) *outpostManager {
	return &outpostManager{binary: binary, port: port, name: name, root: root, accountID: accountID, workingSessionID: uid()}
}

func resolveOutpostBinary(configured string) string {
	if configured != "" {
		return configured
	}
	if env := strings.TrimSpace(os.Getenv("QUICKWORK_AGENT_BINARY")); env != "" {
		return env
	}
	candidates := []string{
		filepath.Join(os.Getenv("LOCALAPPDATA"), "quickwork", "agent", "quickwork-agent.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "Amazon Quick", "resources", "agent", "quickwork-agent.exe"),
		`D:\Program Files\Amazon Quick\resources\agent\quickwork-agent.exe`,
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func findNodeBinary() string {
	if value := strings.TrimSpace(os.Getenv("NODE_REPL_NODE_PATH")); value != "" {
		if info, err := os.Stat(value); err == nil && !info.IsDir() {
			return value
		}
	}
	if value, err := exec.LookPath("node"); err == nil && strings.TrimSpace(value) != "" {
		return value
	}
	candidates := []string{
		filepath.Join(os.Getenv("USERPROFILE"), ".cache", "codex-runtimes", "codex-primary-runtime", "dependencies", "node", "bin", "node.exe"),
		filepath.Join(os.Getenv("ProgramFiles"), "nodejs", "node.exe"),
		filepath.Join(os.Getenv("ProgramFiles(x86)"), "nodejs", "node.exe"),
		filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "nodejs", "node.exe"),
		filepath.Join(os.Getenv("USERPROFILE"), ".local", "bin", "node.exe"),
	}
	if cli := strings.TrimSpace(os.Getenv("CODEX_CLI_PATH")); cli != "" {
		resources := filepath.Dir(filepath.Dir(cli))
		candidates = append([]string{
			filepath.Join(resources, "cua_node", "bin", "node.exe"),
			filepath.Join(resources, "dependencies", "node", "bin", "node.exe"),
		}, candidates...)
	}
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}

func (m *outpostManager) ensure(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id != "" && !m.hasExitedLocked() {
		m.touchLocked()
		return m.id, nil
	}
	m.id = ""
	m.cmd = nil
	binary := resolveOutpostBinary(m.binary)
	if binary == "" {
		return "", fmt.Errorf("quickwork-agent binary not found; set outpost_binary")
	}
	if m.cmd == nil {
		m.token = strings.ReplaceAll(uid(), "-", "")
		logFile, err := os.CreateTemp("", "aws-quickwork-outpost-*.log")
		if err != nil {
			return "", err
		}
		m.log = logFile.Name()
		cmd := exec.Command(binary, "--port", fmt.Sprintf("%d", m.port))
		profilesEnabled := "true"
		if m.root != "" {
			profilesEnabled = "false"
		}
		cmd.Env = append(os.Environ(), "QUICKWORK_BUILD_STAGE=prod", "QUICKWORK_PROFILES_ENABLED="+profilesEnabled)
		nodePath := strings.TrimSpace(m.nodePath)
		if nodePath == "" {
			nodePath = findNodeBinary()
		}
		if nodePath != "" && strings.TrimSpace(os.Getenv("QUICKWORK_NODE_PATH")) == "" {
			cmd.Env = append(cmd.Env, "QUICKWORK_NODE_PATH="+nodePath)
		}
		if m.root != "" {
			cmd.Env = append(cmd.Env, "QUICKWORK_ROOT="+m.root)
		}
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		stdin, err := cmd.StdinPipe()
		if err != nil {
			logFile.Close()
			return "", err
		}
		if err := cmd.Start(); err != nil {
			logFile.Close()
			return "", err
		}
		_ = logFile.Close()
		_, _ = stdin.Write([]byte(m.token + "\n"))
		_ = stdin.Close()
		m.cmd = cmd
		exited := make(chan struct{})
		m.exited = exited
		go func() { _ = cmd.Wait(); close(exited) }()
	}
	startTimeout := m.startTimeout
	if startTimeout <= 0 {
		startTimeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	client := http.Client{Timeout: 2 * time.Second}
	for {
		if err := ctx.Err(); err != nil {
			m.stopLocked()
			return "", fmt.Errorf("outpost did not register: %w; see %s", err, m.log)
		}
		if m.hasExitedLocked() {
			return "", fmt.Errorf("outpost exited early; see %s", m.log)
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", m.port), nil)
		if err != nil {
			m.stopLocked()
			return "", err
		}
		response, err := client.Do(request)
		if err == nil {
			response.Body.Close()
			if response.StatusCode == http.StatusOK {
				if raw, readErr := os.ReadFile(m.log); readErr == nil {
					if bytes.Contains(raw, []byte("No active profile on startup")) || bytes.Contains(raw, []byte("no active/logged-in profile")) {
						m.stopLocked()
						return "", fmt.Errorf("outpost profile is not logged in; see %s", m.log)
					}
					if match := outpostIDPattern.FindSubmatch(raw); match != nil {
						m.id = string(match[1])
						m.touchLocked()
						return m.id, nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-m.exited:
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (m *outpostManager) hasExitedLocked() bool {
	select {
	case <-m.exited:
		return true
	default:
		return false
	}
}

func (m *outpostManager) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *outpostManager) stopLocked() {
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
	if m.cmd != nil && m.cmd.Process != nil && !m.hasExitedLocked() {
		if runtime.GOOS == "windows" {
			_ = exec.Command("taskkill", "/PID", fmt.Sprintf("%d", m.cmd.Process.Pid), "/T", "/F").Run()
		} else {
			_ = m.cmd.Process.Kill()
		}
		select {
		case <-m.exited:
		case <-time.After(3 * time.Second):
		}
	}
	m.cmd = nil
	m.exited = nil
	m.token = ""
	m.id = ""
	m.lastUsed = time.Time{}
}

func (m *outpostManager) touch() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.touchLocked()
}

func (m *outpostManager) touchLocked() {
	m.lastUsed = time.Now()
	m.scheduleIdleStopLocked()
}

func (m *outpostManager) scheduleIdleStopLocked() {
	if m.idleTimeout <= 0 || m.id == "" || m.active > 0 {
		return
	}
	if m.idleTimer != nil {
		m.idleTimer.Stop()
	}
	timeout := m.idleTimeout
	m.idleTimer = time.AfterFunc(timeout, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.active > 0 || time.Since(m.lastUsed) < timeout {
			m.scheduleIdleStopLocked()
			return
		}
		m.stopLocked()
	})
}

func (m *outpostManager) invokeTool(ctx context.Context, callID, name string, arguments json.RawMessage, timeout time.Duration) (json.RawMessage, string) {
	if _, err := m.ensure(ctx); err != nil {
		return nil, err.Error()
	}
	m.mu.Lock()
	m.active += 1
	m.touchLocked()
	port, token := m.port, m.token
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.active -= 1
		m.touchLocked()
		m.mu.Unlock()
	}()
	if port <= 0 || token == "" {
		return nil, "outpost is not ready"
	}
	if len(arguments) == 0 {
		arguments = json.RawMessage(`{}`)
	}
	if !json.Valid(arguments) {
		return nil, "invalid native tool arguments"
	}
	if timeout <= 0 || timeout > 5*time.Minute {
		timeout = 5 * time.Minute
	}
	body, err := json.Marshal(map[string]any{
		"tool_name":          name,
		"arguments":          arguments,
		"wire_paths":         true,
		"tool_call_id":       callID,
		"request_timeout_ms": timeout.Milliseconds(),
	})
	if err != nil {
		return nil, err.Error()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/local/invoke_tool", port), bytes.NewReader(body))
	if err != nil {
		return nil, err.Error()
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: timeout + 5*time.Second}
	response, err := client.Do(request)
	if err != nil {
		return nil, err.Error()
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxOutpostToolResultBytes+1))
	if err != nil {
		return nil, err.Error()
	}
	if len(raw) > maxOutpostToolResultBytes {
		raw = truncatedOutpostResult(raw)
	}
	result := json.RawMessage(raw)
	if !json.Valid(result) {
		result, _ = json.Marshal(map[string]string{"output": string(raw)})
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return result, outpostErrorText(raw, response.StatusCode)
	}
	return result, ""
}

func truncatedOutpostResult(raw []byte) []byte {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) == nil {
		if content, ok := payload["content"].(string); ok {
			payload["content"] = truncateUTF8(content, maxOutpostToolResultBytes-2_000) + "\n[TRUNCATED - file too large for device relay]"
			if encoded, err := json.Marshal(payload); err == nil {
				return encoded
			}
		}
	}
	encoded, _ := json.Marshal(map[string]any{"truncated": true, "error": "Result too large for device relay"})
	return encoded
}

func outpostErrorText(raw []byte, status int) string {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) == nil {
		for _, key := range []string{"error", "message"} {
			if text, ok := payload[key].(string); ok && strings.TrimSpace(text) != "" {
				return text
			}
		}
	}
	return fmt.Sprintf("HTTP %d", status)
}

func (g *generation) selectOutpost(accountID string) *outpostManager {
	if !g.OutpostAuto {
		return nil
	}
	if len(g.outposts) > 0 {
		return g.outposts[accountID]
	}
	if g.OutpostAccountID != "" && accountID != g.OutpostAccountID {
		return nil
	}
	return g.outpost
}

func (g *generation) ensureOutpostForInput(ctx context.Context, input *chatInput) *pluginabi.Error {
	if input.outpost == nil {
		return nil
	}
	id, err := input.outpost.ensure(ctx)
	if err != nil {
		return pluginabi.NewError("outpost_unavailable", err.Error(), 502)
	}
	input.outpostID = id
	input.workingSessionID = input.outpost.workingSessionID
	input.outpostName = input.outpost.name
	input.outpost.touch()
	return nil
}
