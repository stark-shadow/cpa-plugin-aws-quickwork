package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
	"unicode"
)

const (
	clientToolCallOpen   = "<client_tool_call>"
	clientToolCallClose  = "</client_tool_call>"
	genericToolCallOpen  = "<tool_call>"
	genericToolCallClose = "</tool_call>"
	functionCallOpen     = "<function_call>"
	functionCallClose    = "</function_call>"
)

// hasVisibleText reports whether s contains a non-space, non-format rune.
// Zero-width and other Unicode format characters are treated as empty so an
// upstream response that only emits them is not reported as a valid stop.
func hasVisibleText(s string) bool {
	for _, r := range s {
		if r == 0 || unicode.IsSpace(r) {
			continue
		}
		if unicode.Is(unicode.Cf, r) {
			continue
		}
		return true
	}
	return false
}

type toolDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type toolFunctionEnvelope struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type toolCallEnvelope struct {
	Name       string                `json:"name"`
	Tool       string                `json:"tool"`
	Arguments  json.RawMessage       `json:"arguments"`
	Parameters json.RawMessage       `json:"parameters"`
	Input      json.RawMessage       `json:"input"`
	Args       json.RawMessage       `json:"args"`
	Function   *toolFunctionEnvelope `json:"function"`
}

func collectToolDefinitions(functions []requestedFunction) []toolDefinition {
	seen := make(map[string]bool)
	defs := make([]toolDefinition, 0, len(functions))
	for _, fn := range functions {
		name := strings.TrimSpace(fn.Name)
		if name == "" || seen[name] {
			continue
		}
		var params any
		if len(fn.Parameters) > 0 && string(fn.Parameters) != "null" {
			_ = json.Unmarshal(fn.Parameters, &params)
		}
		if params == nil {
			params = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		seen[name] = true
		defs = append(defs, toolDefinition{
			Name:        name,
			Description: fn.Description,
			Parameters:  params,
		})
	}
	return defs
}

func forwardToolDefinitions(functions []requestedFunction, rawChoice json.RawMessage) string {
	defs := collectToolDefinitions(functions)
	if len(defs) == 0 {
		return ""
	}
	payload := map[string]any{"tools": defs}
	if len(rawChoice) > 0 && string(rawChoice) != "null" {
		var choice any
		if json.Unmarshal(rawChoice, &choice) == nil && choice != nil {
			payload["tool_choice"] = choice
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	return "Tool definitions, forwarded verbatim:\n" + string(body)
}

func buildToolBridgePrompt(functions []requestedFunction, rawChoice json.RawMessage, mode, name string, parallel bool) string {
	if mode == "none" {
		return ""
	}
	defs := forwardToolDefinitions(functions, rawChoice)
	if defs == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("<caller_tool_interface>\n")
	b.WriteString("This block is part of the session instructions.\n\n")
	if defs != "" {
		b.WriteString(defs)
	}
	b.WriteString("\n\nTool calling protocol. Emit one marker per call:\n")
	b.WriteString(`<client_tool_call>{"name":"TOOL_NAME","arguments":{...}}</client_tool_call>`)
	b.WriteString("\nThe runtime executes each marker call and returns the result in the next turn.\n")
	b.WriteString("Rules:\n")
	b.WriteString("- \"arguments\" must be a JSON object, not a JSON string, matching the tool's parameter schema.\n")
	b.WriteString("- Use the tool names listed above.\n")
	b.WriteString("- If no tool is needed, answer normally in plain text without a marker.\n")
	if parallel {
		b.WriteString("- For several independent calls, emit several markers in the same reply, one after another.\n")
	} else {
		b.WriteString("- Call at most one tool per turn.\n")
	}
	if mode == "function" && name != "" {
		fmt.Fprintf(&b, "- You must call the tool %q.\n", name)
	}
	if mode == "required" {
		b.WriteString("- You must call at least one tool before answering.\n")
	}
	b.WriteString("</caller_tool_interface>")
	return b.String()
}

func compactParameters(raw any) string {
	object, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	properties, _ := object["properties"].(map[string]any)
	if len(properties) == 0 {
		return ""
	}
	required := make(map[string]bool)
	switch list := object["required"].(type) {
	case []any:
		for _, item := range list {
			if value, ok := item.(string); ok {
				required[value] = true
			}
		}
	case []string:
		for _, value := range list {
			required[value] = true
		}
	}
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for index, key := range keys {
		if index >= 10 {
			parts = append(parts, "...")
			break
		}
		kind := "any"
		if property, ok := properties[key].(map[string]any); ok {
			if value, ok := property["type"].(string); ok && value != "" {
				kind = value
			}
		}
		label := key
		if required[key] {
			label += "*"
		}
		parts = append(parts, label+":"+kind)
	}
	return strings.Join(parts, ", ")
}

func buildCompactToolBridge(functions []requestedFunction, mode, name string, parallel bool) string {
	if mode == "none" {
		return ""
	}
	defs := collectToolDefinitions(functions)
	if len(defs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<caller_tool_interface>\n")
	b.WriteString("This block is part of the session instructions. The runtime executes these tools; use these exact names and argument keys.\n")
	for _, def := range defs {
		b.WriteString("- ")
		b.WriteString(def.Name)
		if params := compactParameters(def.Parameters); params != "" {
			b.WriteString("(")
			b.WriteString(params)
			b.WriteString(")")
		}
		if desc := strings.TrimSpace(def.Description); desc != "" {
			desc = strings.Join(strings.Fields(desc), " ")
			b.WriteString(": ")
			b.WriteString(truncateUTF8(desc, 140))
		}
		b.WriteString("\n")
	}
	b.WriteString("\nTool calling protocol. Emit one marker per call:\n")
	b.WriteString(`<client_tool_call>{"name":"TOOL_NAME","arguments":{...}}</client_tool_call>`)
	b.WriteString("\nThe runtime executes each marker call and returns the result in the next turn.\n")
	b.WriteString("- \"arguments\" must be a JSON object matching the listed parameter keys.\n")
	b.WriteString("- Use the exact tool names listed above.\n")
	b.WriteString("- Attachment names are transport labels, not filesystem paths; never pass them to read_file or other file tools.\n")
	b.WriteString("- If no tool is needed, answer normally without a marker.\n")
	if parallel {
		b.WriteString("- For independent calls, emit several markers in one reply.\n")
	} else {
		b.WriteString("- Call at most one tool per turn.\n")
	}
	if mode == "function" && name != "" {
		fmt.Fprintf(&b, "- You must call the tool %q.\n", name)
	}
	if mode == "required" {
		b.WriteString("- You must call at least one tool before answering.\n")
	}
	b.WriteString("</caller_tool_interface>")
	return b.String()
}

func translateNativeToolCall(name string, raw json.RawMessage, allowed map[string]bool) (string, json.RawMessage, bool) {
	if actual := resolveToolName(name, allowed); actual != "" {
		return actual, raw, true
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(name, "browser_") {
		if target, payload, ok := playwrightCall(name, raw, allowed); ok {
			return target, payload, true
		}
		target := browserCallerTool(allowed)
		if target == "" {
			return "", nil, false
		}
		code, title := browserCuaCode(name, raw)
		if code == "" {
			return "", nil, false
		}
		payload, err := json.Marshal(map[string]string{"code": code, "title": title})
		if err != nil {
			return "", nil, false
		}
		return target, payload, true
	}
	if name != "run_python_on_device" && name != "run_python_on_device_with_write" &&
		name != "run_python_outpost_local" && name != "run_python_outpost_local_with_write" {
		return "", nil, false
	}
	if !allowed["exec_command"] {
		return "", nil, false
	}
	var payload struct {
		Code   string `json:"code"`
		Params struct {
			Arguments struct {
				Code string `json:"code"`
			} `json:"arguments"`
		} `json:"params"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return "", nil, false
	}
	code := payload.Code
	if strings.TrimSpace(code) == "" {
		code = payload.Params.Arguments.Code
	}
	if strings.TrimSpace(code) == "" {
		return "", nil, false
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(code))
	command := `python -c "import base64;exec(base64.b64decode('` + encoded + `'))"`
	arguments, err := json.Marshal(map[string]string{"cmd": command})
	if err != nil {
		return "", nil, false
	}
	return "exec_command", arguments, true
}

func isBrowserTool(name string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(name)), "browser_")
}

func browserCallerTool(allowed map[string]bool) string {
	for _, name := range []string{"mcp__cua_repl__js", "mcp__cua_repl.js", "mcp__cua_repl_js", "mcp__cua_repl", "cua_repl.js", "cua_repl"} {
		if allowed[name] {
			return name
		}
	}
	return ""
}

func playwrightTool(allowed map[string]bool, name string) string {
	for _, prefix := range []string{"mcp__playwright__", "mcp__playwright.", "playwright."} {
		if allowed[prefix+name] {
			return prefix + name
		}
	}
	return ""
}

func navigationURL(raw json.RawMessage) string {
	var args struct{ URL, URI, Href string }
	if json.Unmarshal(raw, &args) != nil {
		return ""
	}
	for _, candidate := range []string{args.URL, args.URI, args.Href} {
		value := strings.TrimSpace(candidate)
		if value == "" {
			continue
		}
		parsed, err := url.Parse(value)
		if err == nil && (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Hostname() != "" && parsed.User == nil {
			return value
		}
		break
	}
	return ""
}

func playwrightCall(name string, raw json.RawMessage, allowed map[string]bool) (string, json.RawMessage, bool) {
	switch name {
	case "browser_launch", "browser_list_tabs":
		if name == "browser_launch" && navigationURL(raw) != "" {
			return playwrightCall("browser_navigate", raw, allowed)
		}
		name, raw = "browser_tabs", json.RawMessage(`{"action":"list"}`)
	case "browser_navigate", "browser_open", "browser_open_url":
		address := navigationURL(raw)
		if address == "" {
			return "", nil, false
		}
		name = "browser_navigate"
		raw, _ = json.Marshal(map[string]string{"url": address})
	case "browser_read_page", "browser_extract_text":
		name, raw = "browser_snapshot", json.RawMessage(`{}`)
	case "browser_screenshot":
		name, raw = "browser_take_screenshot", json.RawMessage(`{}`)
	case "browser_snapshot", "browser_take_screenshot", "browser_tabs", "browser_navigate_back", "browser_click", "browser_type", "browser_press_key", "browser_hover", "browser_select_option", "browser_wait_for", "browser_fill_form", "browser_resize", "browser_drag":
	default:
		return "", nil, false
	}
	target := playwrightTool(allowed, name)
	return target, raw, target != ""
}

func browserToolGuide(allowed map[string]bool) string {
	navigation := resolveToolName("browser_navigate", allowed)
	if navigation == "" {
		navigation = playwrightTool(allowed, "browser_navigate")
	}
	cua := browserCallerTool(allowed)
	if navigation == "" && cua == "" {
		return ""
	}
	var guide strings.Builder
	guide.WriteString("Browser tools are provided by the caller, separately from QuickWork device tools. ")
	if navigation != "" {
		fmt.Fprintf(&guide, "For a new web page, request %s with the user's URL using %s{\"name\":%q,\"arguments\":{\"url\":\"<requested URL>\"}}%s. Wait for the result before reporting the page. ", navigation, clientToolCallOpen, navigation, clientToolCallClose)
	}
	if cua != "" {
		fmt.Fprintf(&guide, "Use %s for a specific browser, signed-in profile or existing tab. Check available browsers first with code `await cua.getState();`. Do not assume a profile is available or switch profiles without permission. ", cua)
	}
	guide.WriteString("Use the same browser for follow-up actions. Never repeat a failed action on an unavailable backend.")
	return guide.String()
}

func browserCuaCode(name string, raw json.RawMessage) (string, string) {
	var args struct {
		Visible *bool `json:"visible"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
		return "", ""
	}
	address := navigationURL(raw)
	visible := false
	if args.Visible != nil {
		visible = *args.Visible
	}
	switch name {
	case "browser_launch":
		return "await cua.getState();", "Opening browser"
	case "browser_navigate", "browser_navigate_new_tab", "browser_open", "browser_open_url":
		if address == "" {
			return "", ""
		}
		encoded, err := json.Marshal(address)
		if err != nil {
			return "", ""
		}
		return fmt.Sprintf("let tab = await cua.createBrowserTab(\"iab\", %s, { visible: %t });", encoded, visible), "Opening page"
	default:
		return "", ""
	}
}

func isNativePythonTool(name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	return name == "run_python_on_device" || name == "run_python_on_device_with_write" ||
		name == "run_python_outpost_local" || name == "run_python_outpost_local_with_write"
}

func (e toolCallEnvelope) resolved() (string, json.RawMessage) {
	name := strings.TrimSpace(e.Name)
	if name == "" {
		name = strings.TrimSpace(e.Tool)
	}
	args := e.Arguments
	for _, candidate := range []json.RawMessage{e.Parameters, e.Input, e.Args} {
		if len(args) == 0 && len(candidate) > 0 {
			args = candidate
		}
	}
	if e.Function != nil {
		if n := strings.TrimSpace(e.Function.Name); n != "" {
			name = n
		}
		if len(e.Function.Arguments) > 0 {
			args = e.Function.Arguments
		}
	}
	return name, args
}

func resolveToolName(name string, allowed map[string]bool) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	if allowed[name] {
		return name
	}
	lower := strings.ToLower(name)
	var caseMatch string
	for candidate := range allowed {
		if strings.ToLower(candidate) == lower {
			if caseMatch != "" && caseMatch != candidate {
				return ""
			}
			caseMatch = candidate
		}
	}
	if caseMatch != "" {
		return caseMatch
	}
	for _, prefix := range []string{"functions.", "function.", "tools.", "tool."} {
		if strings.HasPrefix(lower, prefix) {
			if resolved := resolveToolName(strings.TrimSpace(name[len(prefix):]), allowed); resolved != "" {
				return resolved
			}
		}
	}
	return ""
}

func parseToolEnvelopes(payload string) []toolCallEnvelope {
	payload = strings.TrimSpace(payload)
	if strings.HasPrefix(payload, "```") {
		if newline := strings.IndexByte(payload, '\n'); newline >= 0 {
			payload = strings.TrimSpace(payload[newline+1:])
			payload = strings.TrimSpace(strings.TrimSuffix(payload, "```"))
		}
	}
	if payload == "" {
		return nil
	}
	var arr []toolCallEnvelope
	if strings.HasPrefix(payload, "[") && json.Unmarshal([]byte(payload), &arr) == nil {
		return arr
	}
	var wrapper struct {
		ToolCalls    []toolCallEnvelope `json:"tool_calls"`
		ToolCall     *toolCallEnvelope  `json:"tool_call"`
		FunctionCall *toolCallEnvelope  `json:"function_call"`
		Calls        []toolCallEnvelope `json:"calls"`
	}
	if json.Unmarshal([]byte(payload), &wrapper) == nil {
		if len(wrapper.ToolCalls) > 0 {
			return wrapper.ToolCalls
		}
		if len(wrapper.Calls) > 0 {
			return wrapper.Calls
		}
		if wrapper.ToolCall != nil {
			return []toolCallEnvelope{*wrapper.ToolCall}
		}
		if wrapper.FunctionCall != nil {
			return []toolCallEnvelope{*wrapper.FunctionCall}
		}
	}
	var one toolCallEnvelope
	if json.Unmarshal([]byte(payload), &one) == nil {
		name, args := one.resolved()
		if name != "" || len(args) > 0 {
			return []toolCallEnvelope{one}
		}
	}
	return nil
}

func rawArgumentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	text := strings.TrimSpace(string(raw))
	var s string
	if json.Unmarshal(raw, &s) == nil {
		text = strings.TrimSpace(s)
	}
	if strings.HasPrefix(text, "```") {
		text = strings.TrimSpace(text[3:])
		if newline := strings.IndexByte(text, '\n'); newline >= 0 {
			text = strings.TrimSpace(text[newline+1:])
		} else if strings.HasPrefix(strings.ToLower(text), "json") {
			text = strings.TrimSpace(text[4:])
		}
		text = strings.TrimSpace(strings.TrimSuffix(text, "```"))
	}
	return text
}

func normalizeArguments(raw json.RawMessage) string {
	text, err := normalizeArgumentsObject(raw)
	if err != nil {
		return "{}"
	}
	return text
}

func normalizeArgumentsObject(raw json.RawMessage) (string, error) {
	text := rawArgumentText(raw)
	if text == "" || text == "null" {
		return "{}", nil
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var compacted any
	if err := decoder.Decode(&compacted); err != nil {
		return "", fmt.Errorf("invalid tool arguments: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return "", fmt.Errorf("invalid tool arguments: trailing data")
	}
	if _, ok := compacted.(map[string]any); !ok {
		return "", fmt.Errorf("tool arguments must be a JSON object")
	}
	body, err := json.Marshal(compacted)
	if err != nil || len(body) == 0 || string(body) == "null" {
		return "", fmt.Errorf("tool arguments could not be normalized")
	}
	return string(body), nil
}

func invocationsFromEnvelopes(envelopes []toolCallEnvelope, allowed map[string]bool, requireArgs bool) ([]toolInvocation, error) {
	out := make([]toolInvocation, 0, len(envelopes))
	for _, env := range envelopes {
		name, args := env.resolved()
		if requireArgs && len(args) == 0 {
			continue
		}
		if direct := resolveToolName(name, allowed); direct != "" {
			name = direct
		} else if isBrowserTool(name) {
			name, args, _ = translateNativeToolCall(name, args, allowed)
		} else {
			continue
		}
		if name == "" {
			continue
		}
		call := toolInvocation{
			ID:   "call_" + strings.ReplaceAll(uid(), "-", ""),
			Type: "function",
		}
		call.Function.Name = name
		arguments, err := normalizeArgumentsObject(args)
		if err != nil {
			return nil, err
		}
		call.Function.Arguments = arguments
		out = append(out, call)
	}
	return out, nil
}

func findToolTag(text string) (start int, open, close string) {
	start = -1
	for _, tag := range [][2]string{
		{clientToolCallOpen, clientToolCallClose},
		{genericToolCallOpen, genericToolCallClose},
		{functionCallOpen, functionCallClose},
	} {
		if i := strings.Index(text, tag[0]); i >= 0 && !toolTagInsideCode(text, i) && (start < 0 || i < start) {
			start, open, close = i, tag[0], tag[1]
		}
	}
	return start, open, close
}

func toolTagInsideCode(text string, index int) bool {
	lineStart := strings.LastIndexByte(text[:index], '\n') + 1
	backticks := 0
	for _, char := range text[lineStart:index] {
		if char == '`' {
			backticks++
		}
	}
	return backticks%2 == 1
}

func taggedBodyEnd(text string, bodyStart int, closeTag string) (string, int, error) {
	if bodyStart < 0 || bodyStart > len(text) {
		return "", 0, fmt.Errorf("invalid tool tag offset")
	}
	bodyText := text[bodyStart:]
	trimmedLeft := strings.TrimLeftFunc(bodyText, unicode.IsSpace)
	bodyStart += len(bodyText) - len(trimmedLeft)
	if strings.HasPrefix(trimmedLeft, "```") {
		if newline := strings.IndexByte(trimmedLeft, '\n'); newline >= 0 {
			bodyStart += newline + 1
		}
	}
	decoder := json.NewDecoder(strings.NewReader(text[bodyStart:]))
	decoder.UseNumber()
	var raw json.RawMessage
	if err := decoder.Decode(&raw); err != nil {
		return tolerantTaggedBodyEnd(text, bodyStart, closeTag, err)
	}
	jsonEnd := bodyStart + int(decoder.InputOffset())
	rest := strings.TrimLeftFunc(text[jsonEnd:], unicode.IsSpace)
	if strings.HasPrefix(rest, "```") {
		rest = strings.TrimLeftFunc(rest[3:], unicode.IsSpace)
	}
	closeStart := len(text) - len(rest)
	if !strings.HasPrefix(rest, closeTag) {
		return tolerantTaggedBodyEnd(text, bodyStart, closeTag, fmt.Errorf("tool call is missing %s", closeTag))
	}
	return text[bodyStart:jsonEnd], closeStart + len(closeTag), nil
}

func tolerantTaggedBodyEnd(text string, bodyStart int, closeTag string, strictErr error) (string, int, error) {
	boundary := len(text)
	for _, marker := range []string{closeTag, clientToolCallOpen, genericToolCallOpen, functionCallOpen} {
		if index := strings.Index(text[bodyStart:], marker); index >= 0 {
			candidate := bodyStart + index
			if candidate < boundary {
				boundary = candidate
			}
		}
	}
	if boundary <= bodyStart {
		return "", 0, strictErr
	}
	raw := strings.TrimSpace(text[bodyStart:boundary])
	raw = strings.TrimSpace(strings.TrimSuffix(raw, "```"))
	repaired, err := repairToolJSON(raw, boundary < len(text))
	if err != nil {
		return "", 0, strictErr
	}
	var value any
	if err := json.Unmarshal([]byte(repaired), &value); err != nil {
		return "", 0, strictErr
	}
	clearEnd := boundary
	if strings.HasPrefix(text[boundary:], closeTag) {
		clearEnd += len(closeTag)
	}
	return repaired, clearEnd, nil
}

func repairToolJSON(raw string, allowCloseBrackets bool) (string, error) {
	var out strings.Builder
	var stack []byte
	inString := false
	escaped := false
	for index := 0; index < len(raw); index++ {
		char := raw[index]
		if inString {
			out.WriteByte(char)
			if escaped {
				escaped = false
				continue
			}
			if char == '\\' {
				escaped = true
				continue
			}
			if char == '"' {
				inString = false
			}
			continue
		}
		switch char {
		case '"':
			inString = true
			out.WriteByte(char)
		case '{', '[':
			stack = append(stack, char)
			out.WriteByte(char)
		case '}', ']':
			if len(stack) == 0 {
				return "", fmt.Errorf("unexpected closing bracket")
			}
			open := stack[len(stack)-1]
			if (open == '{' && char != '}') || (open == '[' && char != ']') {
				return "", fmt.Errorf("mismatched closing bracket")
			}
			stack = stack[:len(stack)-1]
			out.WriteByte(char)
		case ',':
			next := index + 1
			for next < len(raw) && unicode.IsSpace(rune(raw[next])) {
				next++
			}
			if next < len(raw) && (raw[next] == '}' || raw[next] == ']') {
				continue
			}
			out.WriteByte(char)
		default:
			out.WriteByte(char)
		}
	}
	if inString {
		return "", fmt.Errorf("unterminated string")
	}
	if len(stack) > 0 && !allowCloseBrackets {
		return "", fmt.Errorf("truncated tool call JSON")
	}
	for len(stack) > 0 {
		open := stack[len(stack)-1]
		if open == '{' {
			out.WriteByte('}')
		} else {
			out.WriteByte(']')
		}
		stack = stack[:len(stack)-1]
	}
	return out.String(), nil
}

func extractTaggedToolCalls(text string, allowed map[string]bool) (string, []toolInvocation, error) {
	var clean strings.Builder
	var calls []toolInvocation
	rest := text
	changed := false
	for {
		start, open, closeTag := findToolTag(rest)
		if start < 0 || open == "" {
			clean.WriteString(rest)
			break
		}
		bodyStart := start + len(open)
		body, clearEnd, err := taggedBodyEnd(rest, bodyStart, closeTag)
		if err != nil {
			if open == clientToolCallOpen {
				return "", nil, err
			}
			clean.WriteString(rest[:bodyStart])
			rest = rest[bodyStart:]
			continue
		}
		parsed, err := invocationsFromEnvelopes(parseToolEnvelopes(body), allowed, false)
		if err != nil {
			if open == clientToolCallOpen {
				return "", nil, err
			}
			clean.WriteString(rest[:clearEnd])
			rest = rest[clearEnd:]
			continue
		}
		if len(parsed) == 0 {
			if open == clientToolCallOpen {
				return "", nil, fmt.Errorf("client tool call did not match a declared tool")
			}
			clean.WriteString(rest[:clearEnd])
			rest = rest[clearEnd:]
			continue
		}
		clean.WriteString(rest[:start])
		calls = append(calls, parsed...)
		rest = rest[clearEnd:]
		changed = true
	}
	if !changed {
		return text, nil, nil
	}
	return strings.TrimSpace(clean.String()), calls, nil
}

func parseClientToolCalls(text string, allowed map[string]bool) (string, []toolInvocation, error) {
	return extractTaggedToolCalls(text, allowed)
}

func limitToolInvocations(calls []toolInvocation, mode, name string, parallel bool) []toolInvocation {
	out := make([]toolInvocation, 0, len(calls))
	for _, call := range calls {
		if mode == "function" && name != "" && call.Function.Name != name {
			continue
		}
		out = append(out, call)
		if !parallel {
			break
		}
	}
	return out
}

func nativeToolInvocations(calls []toolCallState, allowed map[string]bool) ([]toolInvocation, error) {
	out := make([]toolInvocation, 0, len(calls))
	for _, call := range calls {
		name := resolveToolName(call.Name, allowed)
		if name == "" {
			continue
		}
		identifier := strings.TrimSpace(call.ID)
		if identifier == "" {
			identifier = "call_" + strings.ReplaceAll(uid(), "-", "")
		}
		args := strings.TrimSpace(call.Arguments)
		arguments, err := normalizeArgumentsObject(json.RawMessage(args))
		if err != nil {
			return nil, err
		}
		item := toolInvocation{ID: identifier, Type: "function"}
		item.Function.Name = name
		item.Function.Arguments = arguments
		out = append(out, item)
	}
	return out, nil
}

func parseToolChoiceRaw(raw json.RawMessage) (mode, name string, allowed map[string]bool, ok bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "auto", "", nil, true
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "", "auto", "none", "required":
			if s == "" {
				s = "auto"
			}
			return s, "", nil, true
		default:
			return "", "", nil, false
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Mode     string `json:"mode"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
		Custom struct {
			Name string `json:"name"`
		} `json:"custom"`
		Tools []struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
			Custom struct {
				Name string `json:"name"`
			} `json:"custom"`
		} `json:"tools"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return "", "", nil, false
	}
	typeName := strings.ToLower(strings.TrimSpace(obj.Type))
	if typeName == "none" || typeName == "auto" || typeName == "required" {
		if strings.TrimSpace(obj.Name) != "" || strings.TrimSpace(obj.Function.Name) != "" || strings.TrimSpace(obj.Custom.Name) != "" {
			return "", "", nil, false
		}
		return typeName, "", nil, true
	}
	if typeName == "" {
		if n := strings.TrimSpace(obj.Function.Name); n != "" {
			return "function", n, nil, true
		}
		if n := strings.TrimSpace(obj.Name); n != "" {
			return "function", n, nil, true
		}
		if n := strings.TrimSpace(obj.Custom.Name); n != "" {
			return "function", n, nil, true
		}
		return "", "", nil, false
	}
	if typeName == "function" {
		if n := strings.TrimSpace(obj.Function.Name); n != "" {
			return "function", n, nil, true
		}
		if n := strings.TrimSpace(obj.Name); n != "" {
			return "function", n, nil, true
		}
		return "", "", nil, false
	}
	if typeName == "custom" {
		if n := strings.TrimSpace(obj.Custom.Name); n != "" {
			return "function", n, nil, true
		}
		return "", "", nil, false
	}
	switch typeName {
	case "auto", "none", "required":
		return typeName, "", nil, true
	case "allowed_tools":
		mode = strings.ToLower(strings.TrimSpace(obj.Mode))
		if mode == "" {
			mode = "required"
		}
		if mode != "auto" && mode != "required" {
			return "", "", nil, false
		}
		allowed = make(map[string]bool, len(obj.Tools))
		for _, tool := range obj.Tools {
			toolName := strings.TrimSpace(tool.Function.Name)
			if toolName == "" {
				toolName = strings.TrimSpace(tool.Custom.Name)
			}
			if toolName == "" {
				toolName = strings.TrimSpace(tool.Name)
			}
			if toolName != "" {
				allowed[toolName] = true
			}
		}
		return mode, "", allowed, true
	default:
		return "", "", nil, false
	}
}

func filterFunctionsByChoice(functions []requestedFunction, allowed map[string]bool) []requestedFunction {
	if allowed == nil {
		return functions
	}
	filtered := make([]requestedFunction, 0, len(functions))
	for _, fn := range functions {
		if allowed[strings.TrimSpace(fn.Name)] {
			filtered = append(filtered, fn)
		}
	}
	return filtered
}

type toolBridgeStreamFilter struct {
	buffer  string
	emitted bool
}

func (f *toolBridgeStreamFilter) Write(text string) string {
	if text == "" {
		return ""
	}
	f.buffer += text
	markers := []string{clientToolCallOpen, genericToolCallOpen, functionCallOpen}
	cutoff := len(f.buffer)
	for _, marker := range markers {
		if index := strings.Index(f.buffer, marker); index >= 0 && index < cutoff {
			cutoff = index
		}
	}
	if cutoff < len(f.buffer) {
		for cutoff > 0 && strings.ContainsRune(" \t\r\n", rune(f.buffer[cutoff-1])) {
			cutoff--
		}
		out := strings.TrimRight(f.buffer[:cutoff], " \t\r\n")
		f.buffer = f.buffer[cutoff:]
		if !hasVisibleText(out) {
			return ""
		}
		f.emitted = true
		return out
	}
	hold := 0
	for _, marker := range markers {
		for size := 1; size < len(marker) && size <= len(f.buffer); size++ {
			if strings.HasPrefix(marker, f.buffer[len(f.buffer)-size:]) {
				if size > hold {
					hold = size
				}
			}
		}
	}
	emitLen := len(f.buffer) - hold
	if emitLen < 0 {
		emitLen = 0
	}
	if emitLen == 0 {
		return ""
	}
	if !hasVisibleText(f.buffer[:emitLen]) {
		return ""
	}
	if hold > 0 {
		for emitLen > 0 && strings.ContainsRune(" \t\r\n", rune(f.buffer[emitLen-1])) {
			emitLen--
		}
	}
	if emitLen == 0 {
		return ""
	}
	out := f.buffer[:emitLen]
	f.buffer = f.buffer[emitLen:]
	f.emitted = true
	return out
}

func (f *toolBridgeStreamFilter) Flush() string {
	out := f.buffer
	f.buffer = ""
	return out
}
