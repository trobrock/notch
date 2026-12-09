package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/trobrock/notch/internal/extension"
)

const maxSavedResultPage = 3000

func newReadToolResult() extension.Tool {
	return extension.Tool{
		Source: builtinSource,
		Definition: definition(extension.ReadToolResultName, "Read a bounded slice of a saved tool result shortened in the current model context. Copy tool_call_id and offset from the Notch notice. This does not rerun the tool or recover anything the original tool already omitted.", objectSchema(map[string]any{
			"tool_call_id": map[string]any{"type": "string", "minLength": 1, "maxLength": extension.MaxSavedToolCallIDBytes},
			"offset":       map[string]any{"type": "integer", "minimum": 0, "description": "Zero-based byte offset in the saved result (default 0)."},
			"limit":        map[string]any{"type": "integer", "minimum": 1, "maximum": maxSavedResultPage, "description": "Maximum bytes to return (default 3000)."},
		}, "tool_call_id")),
		Execute: func(ctx context.Context, raw json.RawMessage, _ func(string)) (extension.ToolResult, error) {
			if err := checkContext(ctx); err != nil {
				return extension.ToolResult{}, err
			}
			var args struct {
				ID     string `json:"tool_call_id"`
				Offset int    `json:"offset"`
				Limit  *int   `json:"limit"`
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if !json.Valid(raw) {
				return extension.ToolResult{}, errors.New("invalid read_tool_result arguments")
			}
			if err := decoder.Decode(&args); err != nil {
				return extension.ToolResult{}, err
			}
			if strings.TrimSpace(args.ID) == "" || len(args.ID) > extension.MaxSavedToolCallIDBytes || args.Offset < 0 {
				return extension.ToolResult{}, errors.New("provide a valid tool_call_id and a non-negative offset")
			}
			limit := maxSavedResultPage
			if args.Limit != nil {
				limit = *args.Limit
				if limit < 1 || limit > maxSavedResultPage {
					return extension.ToolResult{}, fmt.Errorf("limit must be between 1 and %d", maxSavedResultPage)
				}
			}
			saved, ok := extension.LookupSavedToolResult(ctx, args.ID)
			if !ok {
				return extension.ToolResult{}, errors.New("no recoverable excerpt with that tool_call_id in the current model context")
			}
			size := len(saved.Text)
			if args.Offset >= size {
				return extension.ToolResult{}, fmt.Errorf("offset must be below the saved result size (%d bytes)", size)
			}
			if !utf8.RuneStart(saved.Text[args.Offset]) {
				return extension.ToolResult{}, errors.New("offset splits a UTF-8 character; use the byte offset from the Notch notice or a previous page")
			}
			end := args.Offset + min(limit, size-args.Offset)
			for end < size && end > args.Offset && !utf8.RuneStart(saved.Text[end]) {
				end--
			}
			if end == args.Offset {
				return extension.ToolResult{}, errors.New("limit is too small for the next UTF-8 character; increase it to at least 4")
			}
			notice := fmt.Sprintf("[Saved tool result: bytes %d–%d (end exclusive) of %d. This is not necessarily the original log or source.", args.Offset, end, size)
			if end < size {
				notice += fmt.Sprintf(" Next offset: %d.", end)
			}
			return extension.ToolResult{Content: notice + "]\n\n" + saved.Text[args.Offset:end]}, nil
		},
	}
}
