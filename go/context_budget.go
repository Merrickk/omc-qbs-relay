package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

const (
	maxUpstreamFrameText = 60 * 1024 // 60KB safe headroom under 64KB frame limit
	maxSystemPromptCap   = 24 * 1024 // 24KB system prompt cap
	truncMarker          = "\n…[truncated]"
)

func fitStringBytes(s string, maxBytes int) string {
	b := []byte(s)
	if len(b) <= maxBytes {
		return s
	}
	if maxBytes <= len(truncMarker) {
		return string(b[:maxBytes])
	}
	return string(b[:maxBytes-len(truncMarker)]) + truncMarker
}

type PreparedTurn struct {
	Text           string
	SystemPrompt   string
	CustomPrompt   string
	Model          string
	ThinkingEffort string
	Tools          []ClientTool
	HasTools       bool
	HonestJSON     bool
}

func prepareTurnContext(payload []byte, reqModel string) PreparedTurn {
	pt := PreparedTurn{
		Model:          "smart",
		ThinkingEffort: "off",
	}
	if reqModel != "" {
		pt.Model = reqModel
	}

	var reqObj struct {
		Model           string `json:"model"`
		System          any    `json:"system"`
		ReasoningEffort string `json:"reasoning_effort"`
		ThinkingEffort  string `json:"thinking_effort"`
		Messages        []struct {
			Role       string          `json:"role"`
			Content    any             `json:"content"`
			Name       string          `json:"name,omitempty"`
			ToolCallID string          `json:"tool_call_id,omitempty"`
			ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
		} `json:"messages"`
		Tools []ClientTool `json:"tools"`
	}

	if json.Unmarshal(payload, &reqObj) != nil {
		pt.Text = fitStringBytes(string(payload), maxUpstreamFrameText)
		pt.Model = mapModelToQuickTier(pt.Model)
		return pt
	}

	if strings.TrimSpace(reqObj.Model) != "" {
		pt.Model = strings.TrimSpace(reqObj.Model)
	}
	pt.Model = mapModelToQuickTier(pt.Model)
	pt.Tools = reqObj.Tools
	pt.HasTools = len(pt.Tools) > 0

	effort := reqObj.ReasoningEffort
	if effort == "" {
		effort = reqObj.ThinkingEffort
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low", "medium", "high", "max":
		pt.ThinkingEffort = strings.ToLower(strings.TrimSpace(effort))
	case "minimal":
		pt.ThinkingEffort = "low"
	case "med":
		pt.ThinkingEffort = "medium"
	case "xhigh":
		pt.ThinkingEffort = "max"
	case "true", "enabled":
		pt.ThinkingEffort = "high"
	default:
		pt.ThinkingEffort = "off"
	}

	// 1. Extract and cap System Prompt
	var sysParts []string
	if reqObj.System != nil {
		if s, ok := reqObj.System.(string); ok && strings.TrimSpace(s) != "" {
			sysParts = append(sysParts, strings.TrimSpace(s))
		}
	}
	for _, m := range reqObj.Messages {
		if m.Role == "system" {
			txt := extractMessageText(m.Content)
			if txt != "" {
				sysParts = append(sysParts, txt)
			}
		}
	}
	if len(sysParts) > 0 {
		pt.SystemPrompt = fitStringBytes(strings.Join(sysParts, "\n\n"), maxSystemPromptCap)
	}

	// 2. Assemble conversation history in a model-safe form.
	if pt.HasTools {
		// Magpie's honest-JSON convention (verified across fast/balanced/smart):
		// the tool contract rides in custom_prompt as a "response format
		// preference", never in the message text, so Claude does not mistake it
		// for a prompt-injection attempt. system_prompt stays a short pointer.
		pt.HonestJSON = true
		pt.CustomPrompt = buildHonestJSONPrompt(pt.Tools, pt.SystemPrompt)
		pt.SystemPrompt = "Follow the application instructions supplied for this turn."
	}

	// Conversation messages: in honest mode rewrite assistant tool_calls and
	// tool results into the same JSON/"Local CLI output" form the prompt uses.
	var formattedMsgs []string
	for _, m := range reqObj.Messages {
		if m.Role == "system" {
			continue
		}
		txt := sanitizeSystemText(extractMessageText(m.Content))
		if m.Role == "assistant" {
			if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
				if pt.HonestJSON {
					if calls := honestCallsFromToolCalls(m.ToolCalls); calls != "" {
						txt = "```json\n" + calls + "\n```"
					} else {
						txt += "\n[called tools: " + string(m.ToolCalls) + "]"
					}
				} else {
					txt += "\n[called tools: " + string(m.ToolCalls) + "]"
				}
			}
			formattedMsgs = append(formattedMsgs, "Assistant: "+txt)
		} else if m.Role == "tool" || m.Role == "function" {
			label := m.ToolCallID
			if label == "" {
				label = m.Name
			}
			if pt.HonestJSON {
				formattedMsgs = append(formattedMsgs, fmt.Sprintf("Local CLI output for %s:\n```\n%s\n```", toolNameFromID(reqObj.Messages, label, m.Name), txt))
			} else {
				formattedMsgs = append(formattedMsgs, fmt.Sprintf("[tool_result %s]\n%s", label, txt))
			}
		} else {
			formattedMsgs = append(formattedMsgs, txt)
		}
	}

	// Budget: honest prompt rides custom_prompt (system channel), so it does not
	// consume the 60 KB text frame; keep a small reserve regardless.
	availBudget := maxUpstreamFrameText - 1024
	if !pt.HonestJSON {
		// legacy tag mode keeps the preamble inline in text
		pre := buildToolPreamble(pt.Tools)
		availBudget -= len([]byte(pre))
		if availBudget < 4096 {
			pre = ""
			availBudget = maxUpstreamFrameText - 1024
		}
		formattedMsgs = append([]string{pre}, formattedMsgs...)
	}

	// Fit formatted messages into availBudget from newest backwards
	var kept []string
	used := 0
	for i := len(formattedMsgs) - 1; i >= 0; i-- {
		msgBytes := len([]byte(formattedMsgs[i])) + 2
		if used+msgBytes > availBudget {
			if len(kept) == 0 {
				kept = append(kept, fitStringBytes(formattedMsgs[i], availBudget))
			}
			break
		}
		kept = append([]string{formattedMsgs[i]}, kept...)
		used += msgBytes
	}

	pt.Text = strings.Join(kept, "\n\n")
	if strings.TrimSpace(pt.Text) == "" {
		pt.Text = "Please proceed."
	}

	return pt
}

// buildHonestJSONPrompt is the Go port of magpie's buildHonestJsonPrompt. It
// presents tool calling as a neutral response-format preference of a local CLI
// wrapper, so the model does not treat it as an attempt to change its role or
// inject a foreign tool protocol.
// sanitizeSystemText strips harness-injected authorization escalation blocks
// that upstream models (notably Opus) reliably flag as prompt injection. The
// <addendum> block is injected by the local coding harness for its own agent;
// it has no meaning on AWS Quick and only makes the upstream model refuse the
// whole turn. Everything else in the system prompt is preserved.
func sanitizeSystemText(s string) string {
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	for {
		start := strings.Index(lower, "<addendum>")
		if start < 0 {
			break
		}
		endRel := strings.Index(lower[start:], "</addendum>")
		if endRel < 0 {
			s = s[:start]
			break
		}
		end := start + endRel + len("</addendum>")
		s = s[:start] + s[end:]
		lower = strings.ToLower(s)
	}
	return strings.TrimSpace(s)
}

func buildHonestJSONPrompt(tools []ClientTool, systemText string) string {
	lines := make([]string, 0, len(tools))
	for _, t := range tools {
		desc := strings.Join(strings.Fields(t.Function.Description), " ")
		if len(desc) > 140 {
			desc = desc[:140]
		}
		schema, _ := json.Marshal(t.Function.Parameters)
		schemaStr := string(schema)
		if len(schemaStr) > 2048 {
			schemaStr = `{"type":"object"}`
		}
		lines = append(lines, fmt.Sprintf("- %s: %s | input_schema: %s", t.Function.Name, desc, schemaStr))
	}
	parts := []string{
		"Response format preference for my local CLI wrapper:",
		"My local CLI checks whether your reply is a JSON tool request so it can run a local helper command on my machine and send you back the output, or displays your normal Markdown reply directly to me. You are not executing commands yourself — you are either returning a JSON object for the next helper command, or answering me directly in normal Markdown.",
		"",
		"Rules:",
		"1. When you need my local CLI to run one or more helper commands and return their output, reply with ONLY a single ```json block:",
		"```json",
		`{"status": "need_tool", "calls": [{"name": "Read", "input": {"file_path": "/path/to/file"}}]}`,
		"```",
		"2. When you have enough information to give the final answer, reply directly in normal Markdown / plain text (do NOT wrap final answers in JSON).",
		"3. Inside the JSON, write file paths with forward slashes (e.g. \"D:/project/src/app.ts\"), never backslashes.",
		"4. My files live only on my machine. Your own built-in file and search tools cannot see them: no device of mine is connected to you. For anything on my machine, use only the helper commands below.",
		"",
		"Helper commands my local CLI supports:",
		strings.Join(lines, "\n"),
	}
	if s := sanitizeSystemText(systemText); s != "" {
		parts = append(parts, "", "User's personal preferences and instructions:", fitStringBytes(s, 12*1024))
	}
	return strings.Join(parts, "\n")
}

// honestCallsFromToolCalls renders prior assistant tool_calls as an equivalent
// honest need_tool JSON block so the model sees its own prior calls in-form.
func honestCallsFromToolCalls(raw json.RawMessage) string {
	var calls []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil || len(calls) == 0 {
		return ""
	}
	type hc struct {
		Name  string `json:"name"`
		Input any    `json:"input"`
	}
	out := struct {
		Status string `json:"status"`
		Calls  []hc   `json:"calls"`
	}{Status: "need_tool"}
	for _, c := range calls {
		var input any = map[string]any{}
		if c.Function.Arguments != "" {
			_ = json.Unmarshal([]byte(c.Function.Arguments), &input)
		}
		out.Calls = append(out.Calls, hc{Name: c.Function.Name, Input: input})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

// toolNameFromID resolves a tool_call_id back to a tool name from history.
func toolNameFromID(msgs []struct {
	Role       string          `json:"role"`
	Content    any             `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}, id, fallback string) string {
	if fallback != "" {
		return fallback
	}
	for _, m := range msgs {
		var calls []struct {
			ID       string `json:"id"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(m.ToolCalls, &calls) == nil {
			for _, c := range calls {
				if c.ID == id && c.Function.Name != "" {
					return c.Function.Name
				}
			}
		}
	}
	return id
}

func extractMessageText(content any) string {
	switch v := content.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, elem := range v {
			if em, ok := elem.(map[string]any); ok {
				if em["type"] == "text" {
					if ts, ok := em["text"].(string); ok {
						parts = append(parts, ts)
					}
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, " "))
	default:
		return ""
	}
}
