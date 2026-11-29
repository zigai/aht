package transcript

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestMessagePartsSeparateToolCallsFromOutput(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		raw  string
		want []TextPart
	}{
		{
			"tool_use and tool_result",
			`[{"type":"text","text":"edit it"},{"type":"tool_use","name":"Edit","input":{"patch":"p"}},` +
				`{"type":"tool_result","content":"applied"}]`,
			[]TextPart{
				{Role: "assistant", Text: "edit it"},
				{Role: ToolCallRole, Text: `Edit {"patch":"p"}`},
				{Role: ToolOutputRole, Text: "applied"},
			},
		},
		{
			"toolRequest and toolResponse",
			`[{"type":"toolRequest","toolCall":{"value":{"name":"shell","arguments":{"cmd":"ls"}}}},` +
				`{"type":"toolResponse","toolResult":{"status":"error","error":"denied"}}]`,
			[]TextPart{
				{Role: ToolCallRole, Text: `shell {"cmd":"ls"}`},
				{Role: ToolOutputRole, Text: "denied"},
			},
		},
		{
			"tool-call and tool-result",
			`[{"type":"tool-call","toolName":"read","input":{"path":"a"}},` +
				`{"type":"tool-result","output":"contents"}]`,
			[]TextPart{
				{Role: ToolCallRole, Text: `read {"path":"a"}`},
				{Role: ToolOutputRole, Text: `"contents"`},
			},
		},
		{
			"combined tool state",
			`[{"type":"tool","tool":"bash","state":{"input":{"command":"make"},"output":"built",` +
				`"error":{"message":"warning"}}}]`,
			[]TextPart{
				{Role: ToolCallRole, Text: `bash {"command":"make"}`},
				{Role: ToolOutputRole, Text: "built warning"},
			},
		},
		{
			"pending combined tool",
			`[{"type":"tool","tool":"bash","state":{"input":{"command":"make"}}}]`,
			[]TextPart{{Role: ToolCallRole, Text: `bash {"command":"make"}`}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := MessageParts(
				json.RawMessage(tt.raw),
				"assistant",
				true,
			); !slices.Equal(
				got,
				tt.want,
			) {
				t.Fatalf("MessageParts = %#v, want %#v", got, tt.want)
			}

			if got := MessageParts(json.RawMessage(tt.raw), "assistant", false); len(got) > 1 ||
				len(got) == 1 && got[0].Role != "assistant" {
				t.Fatalf("MessageParts without tools = %#v", got)
			}
		})
	}
}

func TestToolMessagesCaptureOutputAndCalls(t *testing.T) {
	t.Parallel()

	var captures []TextPart

	decoder := &Decoder{
		Conversation: &Conversation{},
		Recognized:   new(bool),
		Emit: func(_ context.Context, role, body, _ string, _ int, _ time.Time) {
			captures = append(captures, TextPart{Role: role, Text: body})
		},
	}

	for _, message := range []string{
		`{"role":"tool","content":"listing"}`,
		`{"role":"toolResult","content":[{"type":"text","text":"result"}]}`,
		`{"role":"assistant","content":"run it","tool_calls":[{"name":"ls"}]}`,
	} {
		var record Record
		if err := json.Unmarshal([]byte(message), &record); err != nil {
			t.Fatal(err)
		}

		decoder.Message(t.Context(), record, "", 0, time.Time{})
	}

	want := []TextPart{
		{Role: ToolOutputRole, Text: "listing"},
		{Role: ToolOutputRole, Text: "result"},
		{Role: "assistant", Text: "run it"},
		{Role: ToolCallRole, Text: `[{"name":"ls"}]`},
	}
	if !slices.Equal(captures, want) {
		t.Fatalf("captures = %#v, want %#v", captures, want)
	}
}
