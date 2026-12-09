package agent

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
)

const (
	freshToolBatchBytes = 36000
	maxFreshToolBytes   = 12000
	maxOldToolBytes     = 4000
)

type toolExcerpt struct {
	header     string
	gap        string
	head, tail int
	recover    bool
}

func (e toolExcerpt) length() int { return len(e.header) + e.head + len(e.gap) + e.tail }

func (e toolExcerpt) text(saved string) string {
	return e.header + saved[:e.head] + e.gap + saved[len(saved)-e.tail:]
}

func isToolResult(b model.Block) bool {
	return b.Type == "tool_result" || b.Type == "function_call_output"
}

func walkToolExcerpts(messages []model.Message, recovery bool, visit func(i, j int, excerpt toolExcerpt)) {
	latest := -1
	var sizes []int
	names := make(map[string]string)
	for i := len(messages) - 1; i >= 0 && latest < 0; i-- {
		for _, block := range messages[i].Content {
			if isToolResult(block) {
				latest = i
				sizes = append(sizes, len(block.Text))
			}
		}
	}
	if latest < 0 {
		return
	}
	low, high := 0, maxFreshToolBytes
	for low < high {
		middle := (low + high + 1) / 2
		total := 0
		for _, size := range sizes {
			total += min(size, middle)
		}
		if total <= freshToolBatchBytes {
			low = middle
		} else {
			high = middle - 1
		}
	}
	for i, message := range messages {
		for j, block := range message.Content {
			if block.Type == "tool_use" || block.Type == "function_call" {
				names[block.ID] = block.Name
			}
			limit := maxOldToolBytes
			if i == latest {
				limit = low
			}
			if isToolResult(block) && len(block.Text) > limit {
				name := names[block.ToolUseID]
				visit(i, j, planToolExcerpt(block.Text, name, block.ToolUseID, limit, recovery))
			}
		}
	}
}

func planToolExcerpt(saved, name, id string, limit int, recovery bool) toolExcerpt {
	label := name
	if label == "" || len(label) > 100 || strings.ContainsAny(label, "\r\n") {
		label = "tool"
	}
	header := fmt.Sprintf("[Notch shortened %s output for this model request. Saved result: %d bytes; middle omitted.", label, len(saved))
	readHint := ""
	if name == "read" {
		readHint = " Any line range below describes the saved page; a read continuation moves past that page, not into the omitted middle."
	}
	gap := "\n\n[Notch omitted the middle here]\n\n"
	recoverHint := ""
	if recovery && id != "" && len(id) <= extension.MaxSavedToolCallIDBytes {
		encodedID, _ := json.Marshal(id)
		recoverHint = fmt.Sprintf(" Recover without rerunning: %s({\"tool_call_id\":%s,\"offset\":", extension.ReadToolResultName, encodedID)
	}
	const close = "]\n\n"
	fallback := ""
	if recoverHint == "" && name == "read" {
		fallback = " Read a narrower line range to recover the source."
	}
	room := limit - len(header) - len(readHint) - len(gap) - len(close) - len(fallback)
	if recoverHint != "" {
		room -= len(recoverHint) + len(strconv.Itoa(limit)) + len("}).")
	}
	if room < 2 {
		const short = "[Notch shortened tool output]"
		return toolExcerpt{header: short[:min(limit, len(short))]}
	}
	head := room * 65 / 100
	tail := room - head
	for head > 0 && !utf8.RuneStart(saved[head]) {
		head--
	}
	for tail > 0 && !utf8.RuneStart(saved[len(saved)-tail]) {
		tail--
	}
	if recoverHint != "" {
		header += recoverHint + strconv.Itoa(head) + "})."
	}
	header += fallback
	return toolExcerpt{header: header + readHint + close, gap: gap, head: head, tail: tail, recover: recoverHint != ""}
}
