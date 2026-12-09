package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
)

func TestReadToolResultPagesByUTF8ByteOffset(t *testing.T) {
	saved := map[string]extension.SavedToolResult{"local": {Text: "a界éz", Excerpt: "visible"}, "other": {Text: "private", Excerpt: "not visible"}}
	request := []model.Message{{Role: "user", Content: []model.Block{{Type: "tool_result", ToolUseID: "local", Text: "visible"}}}}
	ctx := extension.WithSavedToolResults(context.Background(), request, saved)
	tool := newReadToolResult()
	for _, tc := range []struct{ input, suffix, notice string }{
		{`{"tool_call_id":"local","limit":3}`, "\n\na", "Next offset: 1"},
		{`{"tool_call_id":"local","offset":1,"limit":3}`, "\n\n界", "Next offset: 4"},
		{`{"tool_call_id":"local","offset":4}`, "\n\néz", "of 7"},
	} {
		result, err := tool.Execute(ctx, json.RawMessage(tc.input), nil)
		if err != nil || !strings.HasSuffix(result.Content, tc.suffix) || !strings.Contains(result.Content, tc.notice) {
			t.Fatalf("result for %s: %#v, %v", tc.input, result, err)
		}
	}
	for _, input := range []string{
		`{"tool_call_id":"other"}`, `{"tool_call_id":"local","offset":2}`, `{"tool_call_id":"local","offset":7}`,
		`{"tool_call_id":"local","offset":1,"limit":1}`, `{"tool_call_id":"local","limit":3001}`,
		`{"tool_call_id":"local","offset":-1}`, `{"tool_call_id":"local","session":"other"}`, `{"tool_call_id":"local"}{}`,
	} {
		if _, err := tool.Execute(ctx, json.RawMessage(input), nil); err == nil {
			t.Errorf("unexpected success for %s", input)
		}
	}
	if _, err := tool.Execute(context.Background(), json.RawMessage(`{"tool_call_id":"local"}`), nil); err == nil {
		t.Error("unexpected access without the current request")
	}
}
