package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/provider/openrouter"
	"github.com/trobrock/notch/internal/tools"
)

func TestNewestToolBatchSharesBudget(t *testing.T) {
	old := model.Message{Role: "user", Content: []model.Block{{Type: "tool_result", Text: strings.Repeat("x", 20000)}}}
	large := strings.Repeat("界", 6000)
	batch := model.Message{Role: "user", Content: []model.Block{
		{Type: "tool_result", Text: large}, {Type: "tool_result", Text: large},
		{Type: "tool_result", Text: "short"}, {Type: "tool_result", Text: large}, {Type: "tool_result", Text: large},
	}}
	messages := []model.Message{old, batch, model.TextMessage("user", "follow-up")}
	got := contextMessages(messages)
	if len(got[0].Content[0].Text) > maxOldToolBytes || got[1].Content[2].Text != "short" {
		t.Fatal("old budget or short result changed incorrectly")
	}
	var used int
	for i, block := range got[1].Content {
		used += len(block.Text)
		if i != 2 && (len(block.Text) <= maxOldToolBytes || len(block.Text) > maxFreshToolBytes || !utf8.ValidString(block.Text)) {
			t.Fatalf("invalid fresh excerpt %d: %d bytes", i, len(block.Text))
		}
	}
	if used > freshToolBatchBytes || got[1].Content[0].Text != got[1].Content[4].Text || messages[1].Content[0].Text != large {
		t.Fatalf("batch unfair, too large, or mutated history: %d bytes", used)
	}
}

func TestOpenCodeGoWireCanRecoverMiddleOfFreshRead(t *testing.T) {
	const marker = "release code: BLUE-COMET"
	const omitted = "hidden approval: GOLD-ORBIT"
	dir := t.TempDir()
	source := strings.Repeat(strings.Repeat("界", 50)+"\n", 34) + marker + "\n" + strings.Repeat(strings.Repeat("界", 50)+"\n", 25) + omitted + "\n" + strings.Repeat(strings.Repeat("界", 50)+"\n", 95)
	if err := os.WriteFile(filepath.Join(dir, "source.txt"), []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	excerptNotice := regexp.MustCompile(`read_tool_result\((\{[^}]+\})\)`)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role, Content string
				ID            string `json:"tool_call_id"`
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(delta any, finish string) {
			payload, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": delta, "finish_reason": finish}}})
			fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
		}
		switch requests.Add(1) {
		case 1:
			var calls []any
			for i := 0; i < 5; i++ {
				limit := 1
				if i == 0 {
					limit = 100
				}
				calls = append(calls, map[string]any{"index": i, "id": fmt.Sprintf("call_%d", i), "type": "function", "function": map[string]string{
					"name": "read", "arguments": fmt.Sprintf(`{"path":"source.txt","limit":%d}`, limit),
				}})
			}
			send(map[string]any{"tool_calls": calls}, "tool_calls")
		case 2:
			var output string
			for _, msg := range req.Messages {
				if msg.Role == "tool" && msg.ID == "call_0" {
					output = msg.Content
				}
			}
			if !strings.HasPrefix(output, "[Notch shortened read output for this model request.") || !strings.Contains(output, "continuation moves past that page") || len(output) < 11000 || len(output) > 12000 || !utf8.ValidString(output) {
				t.Errorf("unexpected wire excerpt: %d bytes", len(output))
			}
			if !strings.Contains(output, "offset=101") || !strings.Contains(output, marker) || strings.Contains(output, omitted) {
				t.Error("fair allocation did not preserve the evidence and source continuation")
			}
			args := excerptNotice.FindStringSubmatch(output)
			if len(args) != 2 {
				t.Error("missing recovery call in notice")
				send(map[string]string{"content": "recovery notice missing"}, "stop")
				return
			}
			send(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "recovery", "type": "function", "function": map[string]string{"name": extension.ReadToolResultName, "arguments": args[1]}}}}, "tool_calls")
		case 3:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "tool" || last.ID != "recovery" || !strings.HasPrefix(last.Content, "[Saved tool result: bytes ") || !strings.Contains(last.Content, "Next offset:") || !strings.Contains(last.Content, "not necessarily the original log or source") || !strings.Contains(last.Content, omitted) || len(last.Content) > 3250 {
				t.Errorf("bad recovery payload: %q", last.Content[:min(len(last.Content), 220)])
			}
			send(map[string]string{"content": "verified"}, "stop")
		default:
			t.Error("unexpected extra request")
			send(map[string]string{"content": "stop"}, "stop")
		}
	}))
	defer server.Close()
	registry := extension.NewRegistry()
	if err := tools.RegisterBuiltins(registry, dir); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Registry: registry, Provider: openrouter.NewOpenCodeGo(openrouter.OpenCodeGoConfig{APIKey: "test", BaseURL: server.URL}), ProviderName: "opencode-go", Model: "kimi-k3.1-pro", MaxTurns: 4})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "Verify the release code", nil); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 3 {
		t.Fatalf("got %d requests", requests.Load())
	}
}

func TestRecoveryRespectsToolPolicyAndContext(t *testing.T) {
	var hookCalled bool
	registry := extension.NewRegistry()
	if err := tools.RegisterBuiltins(registry, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Registry: registry, Provider: &recordingProvider{}, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if !a.canRecoverToolResults() {
		t.Fatal("recovery should be available by default")
	}
	original := strings.Repeat("z", 20000)
	messages := []model.Message{{Role: "assistant", Content: []model.Block{{Type: "tool_use", Name: "read", ID: "one"}}},
		{Role: "user", Content: []model.Block{{Type: "tool_result", ToolUseID: "one", Text: original}}}}
	request, originals := contextWithToolExcerpts(messages, true)
	ctx := extension.WithSavedToolResults(context.Background(), request, originals)
	if result, ok := extension.LookupSavedToolResult(ctx, "one"); !ok || result.Text != original || messages[1].Content[0].Text != original {
		t.Fatal("expected saved output, without changing history")
	}
	registry.On("context", "test", func(_ context.Context, _ map[string]any) (map[string]any, error) {
		hookCalled = true
		request[1].Content[0].Text = "redacted"
		return nil, nil
	})
	_, _ = registry.RunHooks(context.Background(), "context", nil)
	ctx = extension.WithSavedToolResults(ctx, request, originals)
	if _, ok := extension.LookupSavedToolResult(ctx, "one"); ok || !hookCalled {
		t.Fatal("redacted context still permitted recovery")
	}
	registry.RestrictTools([]string{"read"})
	request, originals = contextWithToolExcerpts(messages, a.canRecoverToolResults())
	if len(originals) != 0 || strings.Contains(request[1].Content[0].Text, extension.ReadToolResultName) || !strings.Contains(request[1].Content[0].Text, "narrower line range") {
		t.Fatal("restricted tool should not be advertised")
	}
}
