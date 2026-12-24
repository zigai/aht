package transcript

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type (
	Record   map[string]json.RawMessage
	TextPart struct {
		Role string
		Text string
	}
	// ToolText is the searchable text of a tool invocation and of its result.
	ToolText struct {
		Call   string
		Output string
	}
)

type messageText struct {
	text    strings.Builder
	calls   strings.Builder
	outputs strings.Builder
}

type messageBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Content   json.RawMessage `json:"content"`
	Input     json.RawMessage `json:"input"`
	Arguments json.RawMessage `json:"arguments"`
}

func MessageParts(raw json.RawMessage, role string, tools bool) []TextPart {
	if text, ok := plainQuotedString(raw); ok {
		return []TextPart{{Role: role, Text: text}}
	}

	var body string
	if json.Unmarshal(raw, &body) == nil {
		return []TextPart{{Role: role, Text: body}}
	}

	if parts, ok := typedMessageParts(raw, role, tools); ok {
		return parts
	}

	var blocks []Record
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}

	return MessageBlockParts(blocks, role, tools)
}

func (block messageBlock) toolText(tools bool) (ToolText, bool) {
	var text ToolText

	switch block.Type {
	case "tool_result":
		if tools {
			text.Output = ContentText(block.Content)
		}
	case "tool_use", "toolCall":
		if tools {
			text.Call = block.Name + " " + string(block.Input) + string(block.Arguments)
		}
	case "image", "thinking", "reasoning":
	default:
		return text, false
	}

	return text, true
}

func MessageBlockParts(blocks []Record, role string, tools bool) []TextPart {
	var collected messageText

	for _, block := range blocks {
		kind := Str(block, "type")
		if kind == "text" || kind == "input_text" || kind == "output_text" {
			collected.text.WriteString(Str(block, "text"))
			collected.text.WriteByte('\n')

			continue
		}

		if tools {
			collected.addTool(ToolContent(block))
		}
	}

	return collected.parts(role)
}

func (text *messageText) addTool(tool ToolText) {
	if tool.Call != "" {
		text.calls.WriteString(tool.Call)
		text.calls.WriteByte('\n')
	}

	if tool.Output != "" {
		text.outputs.WriteString(tool.Output)
		text.outputs.WriteByte('\n')
	}
}

func (text *messageText) parts(role string) []TextPart {
	var parts []TextPart

	for _, part := range []struct {
		role string
		text *strings.Builder
	}{
		{role, &text.text},
		{ToolCallRole, &text.calls},
		{ToolOutputRole, &text.outputs},
	} {
		if part.text.Len() > 0 {
			parts = append(
				parts,
				TextPart{Role: part.role, Text: strings.TrimSuffix(part.text.String(), "\n")},
			)
		}
	}

	return parts
}

func ContentText(raw json.RawMessage) string {
	parts := MessageParts(raw, ToolOutputRole, false)

	var text strings.Builder
	for _, part := range parts {
		text.WriteString(part.Text)
	}

	return text.String()
}

func Str(r Record, key string) string {
	raw := r[key]
	if text, ok := plainQuotedString(raw); ok {
		return text
	}

	var value string

	_ = json.Unmarshal(raw, &value)

	return value
}

func Obj(r Record, key string) Record {
	var value Record

	_ = json.Unmarshal(r[key], &value)

	return value
}

func FirstString(r Record, keys ...string) string {
	for _, key := range keys {
		if value := Str(r, key); value != "" {
			return value
		}
	}

	return ""
}

func ParseTime(raw json.RawMessage) time.Time {
	if text, ok := plainQuotedString(raw); ok {
		return ParseNativeTime(text)
	}

	var text string
	if json.Unmarshal(raw, &text) == nil {
		return ParseNativeTime(text)
	}

	number, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || !(number > 0) {
		return time.Time{}
	}

	const (
		millisThreshold = 1e11
		millisPerSecond = 1000
	)
	if number >= millisThreshold {
		number /= millisPerSecond
	}

	const latestUnixSecond = 253402300799 // Last second representable by RFC3339.
	if number > latestUnixSecond {
		return time.Time{}
	}

	seconds := int64(number)

	return time.Unix(seconds, int64((number-float64(seconds))*float64(time.Second))).UTC()
}

func ParseNativeTime(text string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if value, err := time.Parse(layout, text); err == nil {
			return value
		}
	}

	return time.Time{}
}

// RecognizedRole maps a native message role to a captured role. Native tool
// messages, such as toolResult and the chat-completions tool role, hold tool output.
func RecognizedRole(role string) (string, bool) {
	switch role {
	case "user", "assistant", "context", TypedUserRole, InjectedUserRole:
		return role, true
	case "toolResult", "tool":
		return ToolOutputRole, true
	default:
		return "", false
	}
}

// ToolContent returns the searchable call and output text of a tool block;
// both are empty for other blocks.
func ToolContent(block Record) ToolText {
	switch Str(block, "type") {
	case "tool":
		return ToolBlockText(block)
	case "toolRequest":
		call := Obj(Obj(block, "toolCall"), "value")
		return ToolText{Call: Str(call, "name") + " " + string(call["arguments"]), Output: ""}
	case "toolResponse":
		result := Obj(block, "toolResult")
		if Str(result, "status") == "error" {
			return ToolText{Call: "", Output: Str(result, "error")}
		}

		return ToolText{Call: "", Output: ContentText(Obj(result, "value")["content"])}
	case "tool-call":
		return ToolText{Call: Str(block, "toolName") + " " + string(block["input"]), Output: ""}
	case "tool-result":
		return ToolText{Call: "", Output: string(block["output"])}
	case "tool_result":
		return ToolText{Call: "", Output: ContentText(block["content"])}
	case "tool_use", "toolCall":
		return ToolText{
			Call:   Str(block, "name") + " " + string(block["input"]) + string(block["arguments"]),
			Output: "",
		}
	default:
		return ToolText{Call: "", Output: ""}
	}
}

func ParseStoredTime(value string) time.Time {
	if strings.ContainsAny(value, "-T:") {
		return ParseNativeTime(value)
	}

	return ParseTime(json.RawMessage(value))
}

// ToolBlockText splits a tool part that stores its call and result state
// together into the call, its name and input, and the output, content, or error.
func ToolBlockText(r Record) ToolText {
	state := Obj(r, "state")

	var output []string

	for _, text := range []string{
		Str(state, "output"),
		ContentText(state["content"]),
		Str(state, "error"),
		Str(Obj(state, "error"), "message"),
	} {
		if text != "" {
			output = append(output, text)
		}
	}

	return ToolText{
		Call:   FirstString(r, "tool", "name") + " " + string(state["input"]),
		Output: strings.Join(output, " "),
	}
}

func typedMessageParts(raw json.RawMessage, role string, tools bool) ([]TextPart, bool) {
	var blocks []messageBlock
	if jsonv2.Unmarshal(raw, &blocks) != nil {
		return nil, false
	}

	var collected messageText

	for _, block := range blocks {
		if block.Type == "text" || block.Type == "input_text" || block.Type == "output_text" {
			collected.text.WriteString(block.Text)
			collected.text.WriteByte('\n')

			continue
		}

		tool, supported := block.toolText(tools)
		if !supported {
			return nil, false
		}

		collected.addTool(tool)
	}

	return collected.parts(role), true
}

func plainQuotedString(raw []byte) (string, bool) {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' ||
		!plainJSONString(raw[1:len(raw)-1]) {
		return "", false
	}

	return string(raw[1 : len(raw)-1]), true
}

func plainJSONString(body []byte) bool {
	nonASCII := false

	for _, b := range body {
		if b < ' ' || b == '"' || b == '\\' {
			return false
		}

		nonASCII = nonASCII || b >= utf8.RuneSelf
	}

	return !nonASCII || utf8.Valid(body)
}
