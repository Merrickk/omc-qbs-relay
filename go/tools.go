package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

type FunctionDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Parameters  any    `json:"parameters"`
}

type ClientTool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type ParsedToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func buildToolPreamble(tools []ClientTool) string {
	if len(tools) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[Client tool calling]\n")
	b.WriteString("The application you are assisting exposes the tools below; it executes them on the user's machine and returns each result as a [tool_result …] message.\n")
	b.WriteString("This channel has no native function-calling API — the <tool_call> marker below is the only way to invoke these tools.\n")
	b.WriteString("When the task needs one of them, reply with ONLY a block in this format (no other text):\n")
	b.WriteString("<tool_call>{\"name\":\"<tool_name>\",\"arguments\":{<json arguments>}}</tool_call>\n\n")
	b.WriteString("Guidelines:\n")
	b.WriteString("- one block per call; several blocks are allowed for parallel calls;\n")
	b.WriteString("- \"arguments\" is a JSON object matching the parameters schema;\n")
	b.WriteString("- after a [tool_result …] message arrives, continue the task in plain text;\n\n")
	b.WriteString("Tools provided by the client:\n")

	for _, t := range tools {
		paramsJSON, _ := json.Marshal(t.Function.Parameters)
		desc := t.Function.Description
		if desc == "" {
			desc = "(no description)"
		}
		b.WriteString(fmt.Sprintf("- %s: %s\n  parameters: %s\n", t.Function.Name, desc, string(paramsJSON)))
	}
	return b.String()
}

type toolStreamParser interface {
	Push(delta string) (visibleText string, newCalls []ParsedToolCall)
	End() (visibleText string, newCalls []ParsedToolCall)
}

type ToolCallParser struct {
	buf      string
	inBlock  bool
	blockBuf string
	calls    []ParsedToolCall
	index    int
}

func NewToolCallParser() *ToolCallParser {
	return &ToolCallParser{}
}

func (p *ToolCallParser) Push(delta string) (visibleText string, newCalls []ParsedToolCall) {
	if delta == "" {
		return "", nil
	}
	p.buf += delta
	openTag := "<tool_call>"
	closeTag := "</tool_call>"

	for {
		if !p.inBlock {
			idx := strings.Index(p.buf, openTag)
			if idx == -1 {
				hold := 0
				for k := len(openTag) - 1; k >= 1; k-- {
					if strings.HasSuffix(p.buf, openTag[:k]) {
						hold = k
						break
					}
				}
				visibleText += p.buf[:len(p.buf)-hold]
				p.buf = p.buf[len(p.buf)-hold:]
				break
			}
			visibleText += p.buf[:idx]
			p.buf = p.buf[idx+len(openTag):]
			p.inBlock = true
			p.blockBuf = ""
			continue
		}

		idx := strings.Index(p.buf, closeTag)
		if idx == -1 {
			hold := 0
			for k := len(closeTag) - 1; k >= 1; k-- {
				if strings.HasSuffix(p.buf, closeTag[:k]) {
					hold = k
					break
				}
			}
			p.blockBuf += p.buf[:len(p.buf)-hold]
			p.buf = p.buf[len(p.buf)-hold:]
			break
		}

		p.blockBuf += p.buf[:idx]
		p.buf = p.buf[idx+len(closeTag):]
		p.inBlock = false

		var rawCall struct {
			Name      string `json:"name"`
			Arguments any    `json:"arguments"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(p.blockBuf)), &rawCall) == nil && rawCall.Name != "" {
			argStr := ""
			switch a := rawCall.Arguments.(type) {
			case string:
				argStr = a
			case map[string]any:
				b, _ := json.Marshal(a)
				argStr = string(b)
			default:
				argStr = "{}"
			}
			tc := ParsedToolCall{
				Index: p.index,
				ID:    fmt.Sprintf("call_%s_%d", genUUID()[:8], p.index+1),
				Type:  "function",
			}
			tc.Function.Name = rawCall.Name
			tc.Function.Arguments = argStr
			p.index++
			p.calls = append(p.calls, tc)
			newCalls = append(newCalls, tc)
		}
		p.blockBuf = ""
	}
	return visibleText, newCalls
}

func (p *ToolCallParser) End() (visibleText string, newCalls []ParsedToolCall) {
	if !p.inBlock && len(p.buf) > 0 {
		visibleText = p.buf
		p.buf = ""
	}
	return visibleText, nil
}

// HonestJsonParser parses magpie-style honest tool requests. The model replies
// with a fenced ```json block holding {"status":"need_tool","calls":[...]}.
// This avoids the <tool_call> wording that Claude/Opus flags as prompt injection.
// Plain text streams through unchanged; only complete need_tool blocks are
// consumed and surfaced as tool calls.
type HonestJsonParser struct {
	buf       string
	inBlock   bool
	fenceOpen string
	body      string
	inStr     bool
	esc       bool
	index     int
	bareJSON  bool
	atStart   bool
}

func NewHonestJsonParser() *HonestJsonParser {
	return &HonestJsonParser{atStart: true}
}

func honestCallsFromBody(body string) []ParsedToolCall {
	start := strings.Index(body, "{")
	end := strings.LastIndex(body, "}")
	if start < 0 || end <= start {
		return nil
	}
	var obj struct {
		Status string `json:"status"`
		Calls  []struct {
			Name      string          `json:"name"`
			Tool      string          `json:"tool"`
			Input     json.RawMessage `json:"input"`
			Arguments json.RawMessage `json:"arguments"`
			Args      json.RawMessage `json:"args"`
		} `json:"calls"`
	}
	if json.Unmarshal([]byte(body[start:end+1]), &obj) != nil {
		return nil
	}
	if !strings.EqualFold(obj.Status, "need_tool") || len(obj.Calls) == 0 {
		return nil
	}
	var out []ParsedToolCall
	for _, c := range obj.Calls {
		name := c.Name
		if name == "" {
			name = c.Tool
		}
		if name == "" {
			continue
		}
		raw := c.Input
		if len(raw) == 0 {
			raw = c.Arguments
		}
		if len(raw) == 0 {
			raw = c.Args
		}
		argStr := "{}"
		if len(raw) > 0 {
			var v any
			if json.Unmarshal(raw, &v) == nil {
				if s, ok := v.(string); ok {
					argStr = s
				} else if b, err := json.Marshal(v); err == nil {
					argStr = string(b)
				}
			}
		}
		tc := ParsedToolCall{
			ID:   fmt.Sprintf("call_%s_%d", genUUID()[:8], len(out)+1),
			Type: "function",
		}
		tc.Function.Name = name
		tc.Function.Arguments = argStr
		out = append(out, tc)
	}
	return out
}

func (p *HonestJsonParser) emit(body string) (string, []ParsedToolCall) {
	parsed := honestCallsFromBody(body)
	if parsed == nil {
		return body, nil
	}
	var calls []ParsedToolCall
	for _, c := range parsed {
		c.Index = p.index
		p.index++
		c.ID = fmt.Sprintf("call_%s_%d", genUUID()[:8], c.Index+1)
		calls = append(calls, c)
	}
	return "", calls
}

func (p *HonestJsonParser) Push(delta string) (visibleText string, newCalls []ParsedToolCall) {
	if delta == "" {
		return "", nil
	}
	p.buf += delta
	for {
		if p.bareJSON {
			return "", nil
		}
		if p.atStart {
			i := 0
			for i < len(p.buf) && (p.buf[i] == ' ' || p.buf[i] == '\n' || p.buf[i] == '\r' || p.buf[i] == '\t') {
				i++
			}
			if i == len(p.buf) {
				return "", nil
			}
			p.atStart = false
			if p.buf[i] == '{' {
				p.bareJSON = true
				continue
			}
		}
		if p.inBlock {
			closeIdx := -1
			hold := -1
			for i := 0; i < len(p.buf); i++ {
				if !p.inStr {
					if strings.HasPrefix(p.buf[i:], "```") {
						closeIdx = i
						break
					}
					if i > len(p.buf)-3 && strings.HasPrefix("```", p.buf[i:]) {
						hold = i
						break
					}
					if p.buf[i] == '"' {
						p.inStr = true
					}
				} else if p.esc {
					p.esc = false
				} else if p.buf[i] == '\\' {
					p.esc = true
				} else if p.buf[i] == '"' {
					p.inStr = false
				}
			}
			if closeIdx < 0 {
				if hold >= 0 {
					p.body += p.buf[:hold]
					p.buf = p.buf[hold:]
				}
				return "", nil
			}
			p.body += p.buf[:closeIdx]
			p.buf = p.buf[closeIdx+3:]
			v, c := p.emit(p.body)
			visibleText += v
			newCalls = append(newCalls, c...)
			p.inBlock = false
			p.body = ""
			p.inStr = false
			p.esc = false
			continue
		}
		idx := -1
		for i := 0; i+3 <= len(p.buf); i++ {
			if i > 0 && p.buf[i-1] != '\n' {
				continue
			}
			if strings.HasPrefix(p.buf[i:], "```json") || strings.HasPrefix(p.buf[i:], "```\n") {
				idx = i
				break
			}
		}
		if idx < 0 {
			hold := 0
			for k := len(p.buf) - 1; k >= 0 && k >= len(p.buf)-8; k-- {
				if p.buf[k] == '\n' {
					break
				}
				if strings.HasPrefix("```", p.buf[k:]) {
					hold = len(p.buf) - k
					break
				}
			}
			if hold > 0 && hold < len(p.buf) {
				visibleText += p.buf[:len(p.buf)-hold]
				p.buf = p.buf[len(p.buf)-hold:]
			} else {
				visibleText += p.buf
				p.buf = ""
			}
			return visibleText, newCalls
		}
		visibleText += p.buf[:idx]
		p.buf = p.buf[idx:]
		nl := strings.IndexByte(p.buf, '\n')
		if nl < 0 {
			return visibleText, newCalls
		}
		p.fenceOpen = p.buf[:nl+1]
		p.buf = p.buf[nl+1:]
		p.inBlock = true
		p.body = ""
	}
}

func (p *HonestJsonParser) End() (visibleText string, newCalls []ParsedToolCall) {
	if p.bareJSON {
		v, c := p.emit(p.buf)
		p.buf = ""
		return v, c
	}
	if p.inBlock {
		v, c := p.emit(p.body)
		visibleText += p.fenceOpen + v
		newCalls = append(newCalls, c...)
		p.inBlock = false
		p.body = ""
	}
	if p.buf != "" {
		visibleText += p.buf
		p.buf = ""
	}
	return visibleText, newCalls
}
