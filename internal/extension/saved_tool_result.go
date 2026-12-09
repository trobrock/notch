package extension

import (
	"context"

	"github.com/trobrock/notch/internal/model"
)

const (
	ReadToolResultName      = "read_tool_result"
	MaxSavedToolCallIDBytes = 256
)

type SavedToolResult struct {
	Text    string
	Excerpt string
}

type savedToolResultsKey struct{}

func WithSavedToolResults(ctx context.Context, request []model.Message, saved map[string]SavedToolResult) context.Context {
	if len(saved) == 0 {
		return context.WithValue(ctx, savedToolResultsKey{}, map[string]SavedToolResult(nil))
	}
	visible := make(map[string]SavedToolResult)
	for _, message := range request {
		for _, block := range message.Content {
			if block.Type != "tool_result" && block.Type != "function_call_output" {
				continue
			}
			if original, ok := saved[block.ToolUseID]; ok && original.Excerpt == block.Text {
				visible[block.ToolUseID] = original
			}
		}
	}
	return context.WithValue(ctx, savedToolResultsKey{}, visible)
}

func LookupSavedToolResult(ctx context.Context, id string) (SavedToolResult, bool) {
	saved, _ := ctx.Value(savedToolResultsKey{}).(map[string]SavedToolResult)
	result, ok := saved[id]
	return result, ok
}
