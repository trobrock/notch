package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trobrock/notch/internal/delegation"
	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/luaext"
	"github.com/trobrock/notch/internal/mcp"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/officialext/askuser"
	openaiProvider "github.com/trobrock/notch/internal/provider/openai"
	"github.com/trobrock/notch/internal/resources"
	"github.com/trobrock/notch/internal/session"
)

type fakeProvider struct{ calls int }

type responseProvider struct{ response model.Response }

type providerFunc func(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error)

func (f providerFunc) Stream(ctx context.Context, req model.Request, emit func(model.StreamEvent)) (model.Response, error) {
	return f(ctx, req, emit)
}

func TestSystemPromptForModelAddsBashGuidanceOnlyForClaude(t *testing.T) {
	for _, tc := range []struct {
		name, provider, model string
		wantGuidance          bool
	}{
		{name: "Anthropic", provider: "anthropic", model: "claude-sonnet-4-5", wantGuidance: true},
		{name: "Claude Code", provider: "anthropic-claude-code", model: "sonnet", wantGuidance: true},
		{name: "Claude through OpenRouter", provider: "openrouter", model: "anthropic/claude-sonnet-4.5", wantGuidance: true},
		{name: "other model", provider: "openai", model: "gpt-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := systemPromptForModel("base prompt", tc.provider, tc.model)
			hasBashGuidance := strings.Contains(got, "Do not prefix a bash command")
			hasInspectionGuidance := strings.Contains(got, "prefer the dedicated read, grep, find, and ls tools")
			if hasBashGuidance != tc.wantGuidance || hasInspectionGuidance != tc.wantGuidance {
				t.Fatalf("systemPromptForModel() = %q, want guidance %v", got, tc.wantGuidance)
			}
			if !strings.HasPrefix(got, "base prompt") {
				t.Fatalf("systemPromptForModel() lost base prompt: %q", got)
			}
		})
	}
}

func (p responseProvider) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	return p.response, nil
}

type cancelingAskHost struct {
	extension.Host
	cancel   context.CancelFunc
	mu       sync.Mutex
	statuses [][2]string
}

func (h *cancelingAskHost) Select(context.Context, string, []string) (string, error) {
	h.cancel()
	return "", context.Canceled
}

func (h *cancelingAskHost) SetStatus(key, value string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.statuses = append(h.statuses, [2]string{key, value})
}

func TestMessageEndHookObservesDurableAssistantMessage(t *testing.T) {
	registry := extension.NewRegistry()
	var observed map[string]any
	registry.On("message_end", "failing", func(_ context.Context, _ map[string]any) (map[string]any, error) {
		return nil, errors.New("observational failure")
	})
	registry.On("message_end", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
		observed = event
		return nil, nil
	})
	provider := responseProvider{response: model.Response{
		Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn",
	}}
	a, err := New(Config{Provider: provider, ProviderName: "fake-provider", Registry: registry, Model: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "work", nil); err != nil {
		t.Fatalf("Prompt() returned observational hook error: %v", err)
	}
	message, ok := observed["message"].(model.Message)
	if !ok || message.Role != "assistant" || len(message.Content) != 1 || message.Content[0].Text != "done" {
		t.Fatalf("message_end message = %#v", observed["message"])
	}
	if observed["stop_reason"] != "end_turn" || observed["turn"] != 0 ||
		observed["provider"] != "fake-provider" || observed["model"] != "fake" {
		t.Fatalf("message_end event = %#v", observed)
	}
	if messages := a.Messages(); len(messages) != 2 || messages[1].Role != "assistant" {
		t.Fatalf("durable messages = %#v", messages)
	}
}

func (f *fakeProvider) Stream(_ context.Context, req model.Request, emit func(model.StreamEvent)) (model.Response, error) {
	f.calls++
	if f.calls == 1 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "1", Name: "echo", Arguments: json.RawMessage(`{"value":"hello"}`)}}, StopReason: "tool_use"}, nil
	}
	emit(model.StreamEvent{Type: "thinking_delta", Text: "checked"})
	emit(model.StreamEvent{Type: "text_delta", Text: "done"})
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
}

func TestToolExecutionEndUsesBoundedCleanupContextAfterCancellation(t *testing.T) {
	type contextKey string
	const testKey contextKey = "test-key"

	registry := extension.NewRegistry()
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), testKey, "test-value"))
	if err := registry.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "cancel"},
		Source:     "test",
		Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
			cancel()
			return extension.ToolResult{}, context.Canceled
		},
	}); err != nil {
		t.Fatal(err)
	}
	var hookRan bool
	var hookContextErr error
	var hookDeadline time.Time
	var hookHasDeadline bool
	var hookValue any
	registry.On("tool_execution_end", "test", func(ctx context.Context, _ map[string]any) (map[string]any, error) {
		hookRan = true
		hookContextErr = ctx.Err()
		hookDeadline, hookHasDeadline = ctx.Deadline()
		hookValue = ctx.Value(testKey)
		return nil, nil
	})

	result := (&Agent{registry: registry}).executeTool(ctx, model.Block{Type: "tool_use", ID: "1", Name: "cancel"}, func(Event) {})
	if !result.IsError || !strings.Contains(result.Content, context.Canceled.Error()) {
		t.Fatalf("result = %#v", result)
	}
	if !hookRan {
		t.Fatal("tool_execution_end hook did not run")
	}
	if hookContextErr != nil {
		t.Fatalf("hook context was canceled while running: %v", hookContextErr)
	}
	if !hookHasDeadline {
		t.Fatal("hook context has no cleanup deadline")
	}
	remaining := time.Until(hookDeadline)
	if remaining <= 0 || remaining > toolExecutionEndCleanupTimeout {
		t.Fatalf("hook context deadline remaining = %v", remaining)
	}
	if hookValue != "test-value" {
		t.Fatalf("hook context value = %v", hookValue)
	}
}

func TestToolExecutionEndRetainsActiveContextCancellation(t *testing.T) {
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "complete"},
		Source:     "test",
		Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
			return extension.ToolResult{Content: "done"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	hookStarted := make(chan struct{})
	registry.On("tool_execution_end", "test", func(ctx context.Context, _ map[string]any) (map[string]any, error) {
		close(hookStarted)
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resultCh := make(chan extension.ToolResult, 1)
	go func() {
		resultCh <- (&Agent{registry: registry}).executeTool(ctx, model.Block{Type: "tool_use", ID: "1", Name: "complete"}, func(Event) {})
	}()
	select {
	case <-hookStarted:
	case <-time.After(time.Second):
		t.Fatal("tool_execution_end hook did not start")
	}
	cancel()
	select {
	case result := <-resultCh:
		if !result.IsError || !strings.Contains(result.Content, context.Canceled.Error()) {
			t.Fatalf("result = %#v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("tool_execution_end hook did not observe cancellation")
	}
}

func TestLuaToolExecutionEndCleansUpAfterAskUserCancellation(t *testing.T) {
	registry := extension.NewRegistry()
	ctx, cancel := context.WithCancel(context.Background())
	host := &cancelingAskHost{cancel: cancel}
	if err := askuser.Register(registry, host); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	script := `
notch.on("tool_execution_end", function(event)
  if event.name == "ask_user_question" then
    notch.ui.set_status("awaiting-answer", "")
  end
end)
`
	if err := os.WriteFile(filepath.Join(dir, "cleanup.lua"), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	manager := luaext.NewManager(registry, host)
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.LoadDirs(dir); err != nil {
		t.Fatal(err)
	}

	result := (&Agent{registry: registry}).executeTool(ctx, model.Block{
		Type: "tool_use", ID: "ask-1", Name: "ask_user_question",
		Arguments: json.RawMessage(`{"question":"Continue?","options":[{"label":"Yes"}]}`),
	}, func(Event) {})
	if result.IsError || result.Details["cancelled"] != true {
		t.Fatalf("ask_user_question result = %#v", result)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if !reflect.DeepEqual(host.statuses, [][2]string{{"awaiting-answer", ""}}) {
		t.Fatalf("cleanup statuses = %#v", host.statuses)
	}
}

func TestPromptDoesNotMutateMessagesWhenSessionAppendFails(t *testing.T) {
	store, err := session.New(t.TempDir(), "/work", "fake", "fake")
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{}
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Session: store, Model: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	err = a.Prompt(context.Background(), "must be durable", nil)
	if err == nil || !strings.Contains(err.Error(), "session is closed") {
		t.Fatalf("Prompt() error = %v", err)
	}
	if messages := a.Messages(); len(messages) != 0 {
		t.Fatalf("messages mutated after failed append: %#v", messages)
	}
	if count := a.MessageCount(); count != 0 {
		t.Fatalf("message count = %d, want 0", count)
	}
	if provider.calls != 0 {
		t.Fatalf("provider calls = %d, want 0", provider.calls)
	}
}

func TestPromptFillsEmptyFailedToolResult(t *testing.T) {
	reg := extension.NewRegistry()
	err := reg.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "echo", InputSchema: map[string]any{"type": "object"}}, Source: "test", Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
		return extension.ToolResult{IsError: true}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Provider: &fakeProvider{}, Registry: reg, Model: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	messages := a.Messages()
	if len(messages) < 3 || len(messages[2].Content) != 1 {
		t.Fatalf("messages = %#v", messages)
	}
	result := messages[2].Content[0]
	if !result.IsError || strings.TrimSpace(result.Text) == "" {
		t.Fatalf("empty failed tool result was persisted: %#v", result)
	}
}

func TestPromptExecutesToolAndContinues(t *testing.T) {
	reg := extension.NewRegistry()
	err := reg.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "echo", InputSchema: map[string]any{"type": "object"}}, Source: "test", Execute: func(_ context.Context, args json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		return extension.ToolResult{Content: string(args)}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	provider := &fakeProvider{}
	a, err := New(Config{Provider: provider, Registry: reg, Model: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	var text, thinking string
	var toolArgs json.RawMessage
	if err := a.Prompt(context.Background(), "go", func(e Event) {
		if e.Type == "text_delta" {
			text += e.Text
		}
		if e.Type == "thinking_delta" {
			thinking += e.Text
		}
		if e.Type == "tool_start" {
			toolArgs = append(json.RawMessage(nil), e.Arguments...)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 {
		t.Fatalf("provider calls = %d", provider.calls)
	}
	if text != "done" || thinking != "checked" {
		t.Fatalf("text = %q, thinking = %q", text, thinking)
	}
	if string(toolArgs) != `{"value":"hello"}` {
		t.Fatalf("tool arguments = %s", toolArgs)
	}
	messages := a.Messages()
	if len(messages) != 4 || messages[2].Content[0].Type != "tool_result" {
		t.Fatalf("unexpected messages: %#v", messages)
	}
}

type usageProvider struct{}

func (usageProvider) Stream(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
	cost := 0.0123
	return model.Response{
		Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn",
		InputTokens: 123, OutputTokens: 45, CacheReadTokens: 67, CacheWriteTokens: 8,
		ReasoningTokens: 12, CostUSD: &cost,
	}, nil
}

func TestPromptPersistsProviderUsage(t *testing.T) {
	store, err := session.New(t.TempDir(), "/work", "anthropic", "model-a")
	if err != nil {
		t.Fatal(err)
	}
	path := store.Path()
	a, err := New(Config{
		Provider: usageProvider{}, ProviderName: "anthropic", Registry: extension.NewRegistry(),
		Session: store, Model: "model-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	loaded, err := session.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	if len(loaded.UsageEntries) != 1 {
		t.Fatalf("usage entries = %#v", loaded.UsageEntries)
	}
	entry := loaded.UsageEntries[0]
	if entry.Provider != "anthropic" || entry.Model != "model-a" || entry.Usage.InputTokens != 123 || entry.Usage.OutputTokens != 45 || entry.Usage.CacheReadTokens != 67 || entry.Usage.CacheWriteTokens != 8 || entry.Usage.ReasoningTokens != 12 || entry.Usage.CostUSD == nil || *entry.Usage.CostUSD != 0.0123 || entry.Usage.ProviderCostUSD == nil || *entry.Usage.ProviderCostUSD != 0.0123 || entry.Usage.EstimatedCostUSD != nil || entry.Usage.CostSource != "provider" || entry.StopReason != "end_turn" {
		t.Fatalf("usage entry = %#v", entry)
	}
	if entry.Delegated != nil {
		t.Fatalf("delegated usage unexpectedly present: %#v", entry.Delegated)
	}
}

type delegatedToolProvider struct{ calls int }

func (p *delegatedToolProvider) Stream(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls == 1 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "d1", Name: "delegate", Arguments: json.RawMessage(`{}`)}}, StopReason: "tool_use", InputTokens: 11, OutputTokens: 2}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn", InputTokens: 7, OutputTokens: 3}, nil
}

func TestPromptAggregatesDelegatedUsageAndPersistsAfterTools(t *testing.T) {
	store, err := session.New(t.TempDir(), "/work", "anthropic", "model-a")
	if err != nil {
		t.Fatal(err)
	}
	path := store.Path()
	reg := extension.NewRegistry()
	if err := reg.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "delegate", InputSchema: map[string]any{"type": "object"}},
		Source:     "test",
		Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
			return extension.ToolResult{Content: "ok", Details: map[string]any{"delegated_usage": map[string]any{"turns": 2, "input_tokens": 9, "output_tokens": 4, "wall_ms": 33, "calls": 1}}}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	provider := &delegatedToolProvider{}
	a, err := New(Config{Provider: provider, ProviderName: "anthropic", Registry: reg, Session: store, Model: "model-a"})
	if err != nil {
		t.Fatal(err)
	}
	var turnEnds []Usage
	var delegationEvents []delegation.Usage
	if err := a.Prompt(context.Background(), "go", func(event Event) {
		if event.Type == "turn_end" && event.Usage != nil {
			turnEnds = append(turnEnds, *event.Usage)
		}
		if event.Type == "delegation_usage" && event.DelegationUsage != nil {
			delegationEvents = append(delegationEvents, *event.DelegationUsage)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(turnEnds) != 2 {
		t.Fatalf("turn ends = %#v", turnEnds)
	}
	if len(delegationEvents) != 1 || delegationEvents[0] != (delegation.Usage{Turns: 2, InputTokens: 9, OutputTokens: 4, WallMS: 33, Calls: 1}) {
		t.Fatalf("delegation events = %#v", delegationEvents)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	loaded, err := session.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	if len(loaded.UsageEntries) != 2 || loaded.UsageEntries[0].Delegated == nil || loaded.UsageEntries[1].Delegated != nil {
		t.Fatalf("usage entries = %#v", loaded.UsageEntries)
	}
	if loaded.UsageEntries[0].Delegated.WallMS != 33 || loaded.UsageEntries[0].Delegated.InputTokens != 9 {
		t.Fatalf("delegated persisted = %#v", loaded.UsageEntries[0].Delegated)
	}
}

type zeroCostDelegatedToolProvider struct{ calls int }

func (p *zeroCostDelegatedToolProvider) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	zero := 0.0
	if p.calls == 1 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "d1", Name: "delegate", Arguments: json.RawMessage(`{}`)}}, StopReason: "tool_use", CostUSD: &zero}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn", CostUSD: &zero}, nil
}

func TestPromptCostLimitHandlesDelegatedZeroAndUnknownCosts(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		name := "known zero"
		if unknown {
			name = "unknown"
		}
		t.Run(name, func(t *testing.T) {
			zero := 0.0
			delegated := delegation.Usage{Calls: 1, CostUSD: &zero}
			if unknown {
				delegated.CostUSD = nil
			}
			reg := extension.NewRegistry()
			if err := reg.RegisterTool(extension.Tool{
				Definition: model.ToolDefinition{Name: "delegate", InputSchema: map[string]any{"type": "object"}},
				Source:     "test",
				Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
					return extension.ToolResult{Content: "ok", Details: map[string]any{"delegated_usage": delegated}}, nil
				},
			}); err != nil {
				t.Fatal(err)
			}
			provider := &zeroCostDelegatedToolProvider{}
			a, err := New(Config{Provider: provider, Registry: reg, Model: "model-a", MaxCostUSD: 1})
			if err != nil {
				t.Fatal(err)
			}
			err = a.Prompt(context.Background(), "go", func(Event) {})
			if unknown {
				if !errors.Is(err, ErrPricingUnknown) {
					t.Fatalf("error = %v, want %v", err, ErrPricingUnknown)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

type recordingProvider struct {
	mu       sync.Mutex
	requests []model.Request
	block    <-chan struct{}
}

func (p *recordingProvider) Stream(ctx context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return model.Response{}, ctx.Err()
		}
	}
	text := "done"
	if len(req.Tools) == 0 && len(req.Messages) == 1 && req.SystemPrompt != "" {
		text = "old work summarized"
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: text}}, InputTokens: 20, APIPricingEligible: true}, nil
}

func TestSteeringAndFollowUpQueues(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	provider := &queueTestProvider{started: started, release: release}
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Steer("too early"); err == nil {
		t.Fatal("idle steering succeeded")
	}
	var mu sync.Mutex
	var events []Event
	done := make(chan error, 1)
	go func() {
		done <- a.Prompt(context.Background(), "initial", func(event Event) { mu.Lock(); events = append(events, event); mu.Unlock() })
	}()
	<-started
	steer, err := a.Steer("change direction")
	if err != nil {
		t.Fatal(err)
	}
	follow, err := a.FollowUp("then summarize")
	if err != nil {
		t.Fatal(err)
	}
	if steer.Mode != "steer" || follow.Mode != "follow_up" || steer.ID == follow.ID {
		t.Fatalf("queued = %#v / %#v", steer, follow)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	messages := a.Messages()
	if len(messages) != 6 || messages[2].Content[0].Text != "change direction" || messages[4].Content[0].Text != "then summarize" {
		t.Fatalf("messages = %#v", messages)
	}
	provider.mu.Lock()
	requests := append([]model.Request(nil), provider.requests...)
	provider.mu.Unlock()
	if len(requests) != 3 || requests[1].Messages[len(requests[1].Messages)-1].Content[0].Text != "change direction" || requests[2].Messages[len(requests[2].Messages)-1].Content[0].Text != "then summarize" {
		t.Fatalf("requests = %#v", requests)
	}
	mu.Lock()
	defer mu.Unlock()
	var delivered []string
	for _, event := range events {
		if event.Type == "queue_delivered" && event.Queued != nil {
			delivered = append(delivered, event.Queued.Mode)
		}
	}
	if strings.Join(delivered, ",") != "steer,follow_up" {
		t.Fatalf("delivered = %#v events=%#v", delivered, events)
	}
}

type parallelToolProvider struct {
	calls    int
	requests []model.Request
}

func (p *parallelToolProvider) Stream(_ context.Context, request model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	p.requests = append(p.requests, request)
	if p.calls == 1 {
		return model.Response{Content: []model.Block{
			{Type: "tool_use", ID: "call-1", Name: "parallel_test", Arguments: json.RawMessage(`{"value":"one"}`)},
			{Type: "tool_use", ID: "call-2", Name: "parallel_test", Arguments: json.RawMessage(`{"value":"two"}`)},
			{Type: "tool_use", ID: "call-3", Name: "parallel_test", Arguments: json.RawMessage(`{"value":"three"}`)},
		}, StopReason: "tool_use"}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
}

func TestPromptExecutesParallelToolCallsConcurrentlyAndPreservesOrder(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "parallel_test", InputSchema: map[string]any{"type": "object"}},
		Execute: func(_ context.Context, args json.RawMessage, _ func(string)) (extension.ToolResult, error) {
			started <- struct{}{}
			<-release
			var input struct {
				Value string `json:"value"`
			}
			if err := json.Unmarshal(args, &input); err != nil {
				return extension.ToolResult{}, err
			}
			return extension.ToolResult{Content: input.Value}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	provider := &parallelToolProvider{}
	runner, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- runner.Prompt(context.Background(), "run", nil) }()
	for range 3 {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			<-done
			t.Fatal("tool calls did not execute concurrently")
		}
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if len(provider.requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(provider.requests))
	}
	messages := provider.requests[1].Messages
	results := messages[len(messages)-1].Content
	if len(results) != 3 || results[0].ToolUseID != "call-1" || results[0].Text != "one" || results[1].ToolUseID != "call-2" || results[1].Text != "two" || results[2].ToolUseID != "call-3" || results[2].Text != "three" {
		t.Fatalf("tool results = %#v", results)
	}
}

type longToolLoopProvider struct{ calls int }

func (p *longToolLoopProvider) Stream(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls <= 50 {
		return model.Response{
			Content: []model.Block{{
				Type: "tool_use", ID: fmt.Sprintf("call-%d", p.calls), Name: "continue_test", Arguments: json.RawMessage(`{}`),
			}},
			StopReason: "tool_use",
		}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
}

func TestPromptHasNoFixedTurnLimit(t *testing.T) {
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "continue_test", InputSchema: map[string]any{"type": "object"}},
		Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
			return extension.ToolResult{Content: "continue"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	provider := &longToolLoopProvider{}
	a, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "run", nil); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 51 {
		t.Fatalf("provider calls = %d, want 51", provider.calls)
	}
}

type queueTestProvider struct {
	mu       sync.Mutex
	requests []model.Request
	started  chan struct{}
	release  chan struct{}
	calls    int
}

func (p *queueTestProvider) Stream(ctx context.Context, request model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.requests = append(p.requests, request)
	p.mu.Unlock()
	if call == 1 {
		close(p.started)
		select {
		case <-p.release:
		case <-ctx.Done():
			return model.Response{}, ctx.Err()
		}
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: fmt.Sprintf("answer-%d", call)}}, StopReason: "end_turn"}, nil
}

func TestThinkingLevelForwardedAndSetDoesNotWaitForPrompt(t *testing.T) {
	blocked := make(chan struct{})
	provider := &recordingProvider{block: blocked}
	thinkingChanged := make(chan string, 1)
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "fake", ThinkingLevel: "low",
		OnThinkingChange: func(level string) { thinkingChanged <- level },
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Prompt(context.Background(), "go", nil) }()
	for deadline := time.Now().Add(time.Second); ; {
		provider.mu.Lock()
		started := len(provider.requests) != 0
		provider.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prompt did not reach provider")
		}
		time.Sleep(time.Millisecond)
	}
	setDone := make(chan error, 1)
	go func() { setDone <- a.SetThinkingLevel("xhigh") }()
	select {
	case err := <-setDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("SetThinkingLevel waited for active Prompt")
	}
	select {
	case level := <-thinkingChanged:
		if level != "xhigh" {
			t.Fatalf("thinking change = %q", level)
		}
	case <-time.After(time.Second):
		t.Fatal("thinking change callback was not called")
	}
	close(blocked)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	got := provider.requests[0].ReasoningLevel
	provider.mu.Unlock()
	if got != "low" {
		t.Fatalf("reasoning level = %q", got)
	}
}

func TestEstimatedTokensUsesUTF8Bytes(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want int
	}{
		{name: "empty", data: nil, want: 0},
		{name: "ascii", data: []byte("abcdefghijkl"), want: 4},
		{name: "round up", data: []byte("abcd"), want: 2},
		{name: "multibyte", data: []byte("你好"), want: 2},
		{name: "malformed", data: []byte{0xff, 0xfe, 0xfd, 0xfc}, want: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := estimatedTokens(test.data); got != test.want {
				t.Fatalf("estimatedTokens(%q) = %d, want %d", test.data, got, test.want)
			}
		})
	}
}

func TestPromptUsesStableSessionCacheKeyAndEstimatesCost(t *testing.T) {
	first, err := session.New(t.TempDir(), "/work", "anthropic", "claude-sonnet-4-5")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	provider := &recordingProvider{}
	a, err := New(Config{
		Provider: provider, ProviderName: "anthropic", Registry: extension.NewRegistry(),
		Session: first, Model: "claude-sonnet-4-5", CacheRetention: "long",
	})
	if err != nil {
		t.Fatal(err)
	}
	var turnUsage *Usage
	if err := a.Prompt(context.Background(), "first", func(event Event) {
		if event.Type == "turn_end" {
			turnUsage = event.Usage
		}
	}); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	request := provider.requests[0]
	provider.mu.Unlock()
	if request.CacheRetention != "long" || request.CacheKey != "notch-"+first.Header.ID {
		t.Fatalf("cache request = %#v", request)
	}
	if turnUsage == nil || turnUsage.CostUSD == nil || turnUsage.EstimatedCostUSD == nil || turnUsage.ProviderCostUSD != nil || turnUsage.CostSource != "api_list_price_estimate" || turnUsage.PricingVersion == "" {
		t.Fatalf("turn usage = %#v", turnUsage)
	}
	if got, want := *turnUsage.CostUSD, 0.00006; math.Abs(got-want) > 1e-12 {
		t.Fatalf("estimated cost = %v, want %v", got, want)
	}

	second, err := session.New(t.TempDir(), "/work", "anthropic", "claude-sonnet-4-5")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	old, err := a.ResumeSession(second)
	if err != nil || old != first {
		t.Fatalf("ResumeSession() = %#v, %v", old, err)
	}
	if err := a.Prompt(context.Background(), "second", nil); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	secondRequest := provider.requests[1]
	provider.mu.Unlock()
	if secondRequest.CacheKey != "notch-"+second.Header.ID || secondRequest.CacheKey == request.CacheKey {
		t.Fatalf("resumed cache key = %q", secondRequest.CacheKey)
	}
}

func TestManualCompactionPersists(t *testing.T) {
	store, err := session.New(t.TempDir(), t.TempDir(), "fake", "fake")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, message := range []model.Message{
		model.TextMessage("user", "old task"), model.TextMessage("assistant", "old answer"),
		model.TextMessage("user", "recent task"), model.TextMessage("assistant", "recent answer"),
	} {
		if err := store.AppendMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	provider := &recordingProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Session: store, Model: "fake",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 20000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Compact(context.Background(), "focus on files", false, nil); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(contents), `"type":"compaction"`) || !strings.Contains(string(contents), `"summary":"old work summarized"`) {
		t.Fatalf("durable compaction record missing: %s", contents)
	}
	if len(store.UsageEntries) != 1 || store.UsageEntries[0].Provider != "fake" || store.UsageEntries[0].Usage.InputTokens != 20 {
		t.Fatalf("compaction usage = %#v", store.UsageEntries)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 || provider.requests[0].CacheRetention != "none" {
		t.Fatalf("compaction cache config = %#v", provider.requests)
	}
}

func TestCompactionTrimsLargeToolResultsBeforeSummarizing(t *testing.T) {
	store, err := session.New(t.TempDir(), t.TempDir(), "fake", "fake")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	large := strings.Repeat("tool output ", 100000)
	for _, message := range []model.Message{
		model.TextMessage("user", "old task"),
		{Role: "assistant", Content: []model.Block{{Type: "tool_use", ID: "1", Name: "read", Arguments: json.RawMessage(`{"path":"large"}`)}}},
		{Role: "user", Content: []model.Block{{Type: "tool_result", Text: large, ToolUseID: "1"}}},
		model.TextMessage("assistant", "old answer"),
		model.TextMessage("user", "recent task"),
		model.TextMessage("assistant", "recent answer"),
	} {
		if err := store.AppendMessage(message); err != nil {
			t.Fatal(err)
		}
	}

	provider := &recordingProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Session: store, Model: "fake",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 20000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}

	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(provider.requests))
	}
	payload := provider.requests[0].Messages[0].Content[0].Text
	if !strings.Contains(payload, "Notch shortened") {
		t.Fatal("summary payload did not mark the trimmed tool result")
	}
	if strings.Contains(payload, large) || len(payload) > maxFreshToolBytes+2000 {
		t.Fatalf("summary payload retained oversized tool output: %d bytes", len(payload))
	}
}

func TestCompactionFitsCompleteOpenAIWireRequest(t *testing.T) {
	const wireLimit = 1024 * 1024
	var requestBytes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		requestBytes = len(body)
		if requestBytes > wireLimit {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"bounded summary\"}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":100,\"output_tokens\":2}}}\n\n")
	}))
	defer server.Close()

	a, err := New(Config{
		Provider:     openaiProvider.New(openaiProvider.Config{BaseURL: server.URL, HTTPClient: server.Client()}),
		ProviderName: "openai", Registry: extension.NewRegistry(), Model: "test",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 400000, ReserveTokens: 16000, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 300; i++ {
		a.messages = append(a.messages,
			model.TextMessage("user", fmt.Sprintf("task-%03d %s", i, strings.Repeat("u", 2000))),
			model.Message{Role: "assistant", Content: []model.Block{
				{Type: "thinking", Text: strings.Repeat("r", 500), Signature: strings.Repeat("s", 8000)},
				{Type: "text", Text: "answer"},
			}},
		)
	}
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	if requestBytes == 0 || requestBytes > wireLimit {
		t.Fatalf("OpenAI wire request = %d bytes, limit = %d", requestBytes, wireLimit)
	}
	t.Logf("OpenAI wire request = %d bytes (limit %d)", requestBytes, wireLimit)
	if !strings.Contains(a.messages[0].Content[0].Text, "bounded summary") {
		t.Fatalf("compaction summary was not applied: %#v", a.messages[0])
	}
}

func TestCompactionRetriesTransientFailureAndEmitsOneTerminalEvent(t *testing.T) {
	provider := &retryProvider{failures: 1}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "m",
		Retry:      RetryConfig{MaxAttempts: 2, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond},
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.messages = []model.Message{
		model.TextMessage("user", "old task"), model.TextMessage("assistant", "old answer"),
		model.TextMessage("user", "recent task"), model.TextMessage("assistant", "recent answer"),
	}
	var starts, ends, retries, leakedOutput int
	var terminal Event
	if err := a.Compact(context.Background(), "", false, func(event Event) {
		switch event.Type {
		case "compaction_start":
			starts++
		case "compaction_end":
			ends++
			terminal = event
		case "provider_retry":
			retries++
		case "text_delta", "thinking_delta":
			leakedOutput++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || starts != 1 || ends != 1 || retries != 1 || leakedOutput != 0 {
		t.Fatalf("calls=%d starts=%d ends=%d retries=%d leaked=%d", provider.calls, starts, ends, retries, leakedOutput)
	}
	if terminal.Aborted || terminal.Text != "" || terminal.ContextUsage == nil {
		t.Fatalf("terminal event = %#v", terminal)
	}
}

func TestCompactionFailureEmitsAbortedTerminalAndPreservesContext(t *testing.T) {
	provider := &retryProvider{failures: 1, emitOnError: true}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "m",
		Retry:      RetryConfig{MaxAttempts: 3, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond},
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.messages = []model.Message{
		model.TextMessage("user", "old task"), model.TextMessage("assistant", "old answer"),
		model.TextMessage("user", "recent task"), model.TextMessage("assistant", "recent answer"),
	}
	before := cloneMessages(a.messages)
	var events []Event
	err = a.Compact(context.Background(), "", false, func(event Event) { events = append(events, event) })
	if err == nil || provider.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, provider.calls)
	}
	if !reflect.DeepEqual(a.messages, before) {
		t.Fatalf("failed compaction changed context: %#v", a.messages)
	}
	if len(events) < 2 || events[0].Type != "compaction_start" || events[len(events)-1].Type != "compaction_end" || !events[len(events)-1].Aborted || events[len(events)-1].Text == "" {
		t.Fatalf("events = %#v", events)
	}
}

type preservingSummaryProvider struct {
	calls    int
	payloads []string
}

func (p *preservingSummaryProvider) Stream(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	payload := req.Messages[0].Content[0].Text
	p.payloads = append(p.payloads, payload)
	return model.Response{Content: []model.Block{{Type: "text", Text: "Path: internal/agent/context.go\nError: payload too large\nDecision: keep append-only sessions\nNext: run make check"}}}, nil
}

func TestCanceledCompactionMarksTerminalEvent(t *testing.T) {
	a, err := New(Config{
		Provider: &errorProvider{err: context.Canceled}, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.messages = []model.Message{
		model.TextMessage("user", "old task"), model.TextMessage("assistant", "old answer"),
		model.TextMessage("user", "recent task"), model.TextMessage("assistant", "recent answer"),
	}
	var terminal Event
	err = a.Compact(context.Background(), "", false, func(event Event) {
		if event.Type == "compaction_end" {
			terminal = event
		}
	})
	if !errors.Is(err, context.Canceled) || !terminal.Aborted || !terminal.Canceled {
		t.Fatalf("err=%v terminal=%#v", err, terminal)
	}
}

func TestRepeatedCompactionPreservesPriorSummaryContext(t *testing.T) {
	provider := &preservingSummaryProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.messages = []model.Message{
		model.TextMessage("user", "Fix internal/agent/context.go after payload too large; keep append-only sessions"),
		model.TextMessage("assistant", "I will run make check"),
		model.TextMessage("user", "first recent task"), model.TextMessage("assistant", "first recent answer"),
	}
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	a.messages = append(a.messages, model.TextMessage("user", "second recent task"), model.TextMessage("assistant", "second recent answer"))
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || len(provider.payloads) != 2 || !strings.Contains(provider.payloads[1], "[Conversation summary]") {
		t.Fatalf("calls=%d payloads=%q", provider.calls, provider.payloads)
	}
	final := a.messages[0].Content[0].Text
	for _, exact := range []string{"internal/agent/context.go", "payload too large", "append-only sessions", "make check"} {
		if !strings.Contains(final, exact) {
			t.Fatalf("final summary lost %q: %q", exact, final)
		}
	}
	if len(a.messages) < 2 || a.messages[1].Role != "user" || a.messages[1].Content[0].Type == "tool_result" {
		t.Fatalf("invalid retained turn boundary: %#v", a.messages)
	}
}

func TestCompactionSplitsOversizedToolTurnAtAssistantBoundary(t *testing.T) {
	provider := &preservingSummaryProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	toolExchange := func(id, result string) []model.Message {
		return []model.Message{
			{Role: "assistant", Content: []model.Block{{Type: "tool_use", ID: id, Name: "read", Arguments: json.RawMessage(`{"path":"file"}`)}}},
			{Role: "user", Content: []model.Block{{Type: "tool_result", ToolUseID: id, Text: result}}},
		}
	}
	a.messages = append(a.messages, model.TextMessage("user", "complete a long task"))
	a.messages = append(a.messages, toolExchange("1", strings.Repeat("old ", 100))...)
	a.messages = append(a.messages, toolExchange("2", strings.Repeat("middle ", 100))...)
	latest := toolExchange("3", "latest result")
	a.messages = append(a.messages, latest...)
	a.compaction.KeepRecentTokens = estimateMessages(latest)

	if split := a.compactionSplitLocked(); split != 5 {
		t.Fatalf("split = %d, want 5", split)
	}
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 1 || len(a.messages) != 3 {
		t.Fatalf("calls=%d messages=%#v", provider.calls, a.messages)
	}
	if a.messages[1].Role != "assistant" || a.messages[1].Content[0].ID != "3" {
		t.Fatalf("retained context does not start with the tool call: %#v", a.messages[1])
	}
	if a.messages[2].Role != "user" || a.messages[2].Content[0].ToolUseID != "3" {
		t.Fatalf("retained tool result was orphaned: %#v", a.messages[2])
	}
}

func TestCompactionWaitsWhenOnlyPriorSummaryCanBeRemoved(t *testing.T) {
	provider := &preservingSummaryProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	toolExchange := func(id string) []model.Message {
		return []model.Message{
			{Role: "assistant", Content: []model.Block{{Type: "tool_use", ID: id, Name: "read", Arguments: json.RawMessage(`{"path":"file"}`)}}},
			{Role: "user", Content: []model.Block{{Type: "tool_result", ToolUseID: id, Text: strings.Repeat("result ", 100)}}},
		}
	}
	a.messages = append(a.messages, model.TextMessage("user", "complete a long task"))
	a.messages = append(a.messages, toolExchange("1")...)
	a.messages = append(a.messages, toolExchange("2")...)

	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Compact(context.Background(), "", false, nil); !errors.Is(err, ErrNothingToCompact) {
		t.Fatalf("second compaction error = %v, want ErrNothingToCompact", err)
	}
	if provider.calls != 1 {
		t.Fatalf("summary calls = %d, want 1", provider.calls)
	}

	a.messages = append(a.messages, toolExchange("3")...)
	if err := a.Compact(context.Background(), "", false, nil); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 {
		t.Fatalf("summary calls after a new safe boundary = %d, want 2", provider.calls)
	}
}

func TestCompactionRecognizesFunctionCallBoundaries(t *testing.T) {
	a, err := New(Config{
		Provider: &preservingSummaryProvider{}, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	functionExchange := func(id string) []model.Message {
		return []model.Message{
			{Role: "assistant", Content: []model.Block{{Type: "function_call", ID: id, Name: "read", Arguments: json.RawMessage(`{"path":"file"}`)}}},
			{Role: "user", Content: []model.Block{{Type: "function_call_output", ToolUseID: id, Text: "result"}}},
		}
	}
	a.messages = append(a.messages, model.TextMessage("user", "complete a long task"))
	a.messages = append(a.messages, functionExchange("1")...)
	a.messages = append(a.messages, functionExchange("2")...)

	if split := a.compactionSplitLocked(); split != 3 {
		t.Fatalf("split = %d, want 3", split)
	}
	mixedResult := model.Message{Role: "user", Content: []model.Block{
		{Type: "function_call_output", ToolUseID: "2", Text: "result"},
		{Type: "text", Text: "not a safe user boundary"},
	}}
	if normalUserPrompt(mixedResult) {
		t.Fatal("function call output was treated as a normal user prompt")
	}
}

func TestCompactionDoesNotReplaceOnlyPriorSummary(t *testing.T) {
	a, err := New(Config{
		Provider: &preservingSummaryProvider{}, Registry: extension.NewRegistry(), Model: "m",
		Compaction: CompactionConfig{Enabled: false, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 10000},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.messages = []model.Message{
		model.TextMessage("user", "[Conversation summary]\n\nprior work"),
		model.TextMessage("user", "recent task"),
		model.TextMessage("assistant", "recent answer"),
	}
	if split := a.compactionSplitLocked(); split != -1 {
		t.Fatalf("split = %d, want -1", split)
	}
	if err := a.Compact(context.Background(), "", true, nil); !errors.Is(err, ErrNothingToCompact) {
		t.Fatalf("compaction error = %v, want ErrNothingToCompact", err)
	}
}

func TestAutomaticCompactionAndReset(t *testing.T) {
	store, err := session.New(t.TempDir(), t.TempDir(), "fake", "fake")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, message := range []model.Message{
		model.TextMessage("user", "first task with substantial old context"),
		model.TextMessage("assistant", "first answer with substantial old context"),
		model.TextMessage("user", "recent task"),
	} {
		if err := store.AppendMessage(message); err != nil {
			t.Fatal(err)
		}
	}
	provider := &recordingProvider{}
	a, err := New(Config{
		Provider: provider, Registry: extension.NewRegistry(), Session: store, Model: "fake",
		Compaction: CompactionConfig{Enabled: true, ContextWindow: 50, ReserveTokens: 10, KeepRecentTokens: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	var starts, ends int
	if err := a.Prompt(context.Background(), "newest task", func(event Event) {
		if event.Type == "compaction_start" && event.Auto {
			starts++
		}
		if event.Type == "compaction_end" && event.Auto {
			ends++
		}
	}); err != nil {
		t.Fatal(err)
	}
	if starts != 1 || ends != 1 {
		t.Fatalf("compaction events = %d/%d", starts, ends)
	}
	messages := a.Messages()
	if len(messages) < 2 || messages[0].Content[0].Text[:22] != "[Conversation summary]" {
		t.Fatalf("messages were not compacted: %#v", messages)
	}
	if messages[1].Content[0].Type == "tool_result" {
		t.Fatal("recent context starts with a tool result")
	}
	if _, err := a.ResetConversation(store); err != nil {
		t.Fatal(err)
	}
	if len(a.Messages()) != 0 || len(store.Messages) != 0 {
		t.Fatal("reset did not clear conversation")
	}
}

func TestSwitchProviderPreservesContextAndRecordsSession(t *testing.T) {
	store, err := session.New(t.TempDir(), "/work", "old", "old-model")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.AppendMessage(model.TextMessage("user", "keep me")); err != nil {
		t.Fatal(err)
	}
	oldProvider, nextProvider := &recordingProvider{}, &recordingProvider{}
	a, err := New(Config{Provider: oldProvider, Registry: extension.NewRegistry(), Model: "old-model", Session: store, Compaction: CompactionConfig{ContextWindow: 100}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SwitchProvider("new", nextProvider, "new-model", 999); err != nil {
		t.Fatal(err)
	}
	if len(a.Messages()) != 1 || a.Messages()[0].Content[0].Text != "keep me" || a.model != "new-model" || a.provider != nextProvider || a.compaction.ContextWindow != 999 {
		t.Fatalf("switched agent = %#v", a)
	}
	if len(store.Entries) != 1 || !strings.Contains(string(store.Entries[0]), `"type":"model_change"`) {
		t.Fatalf("session entries = %s", store.Entries)
	}
}

func TestResumeSessionRestoresMessages(t *testing.T) {
	oldSession, err := session.New(t.TempDir(), "/old", "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer oldSession.Close()
	nextSession, err := session.New(t.TempDir(), "/next", "p", "m")
	if err != nil {
		t.Fatal(err)
	}
	defer nextSession.Close()
	if err := nextSession.AppendMessage(model.TextMessage("user", "restored")); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Provider: &recordingProvider{}, Registry: extension.NewRegistry(), Model: "m", Session: oldSession})
	if err != nil {
		t.Fatal(err)
	}
	old, err := a.ResumeSession(nextSession)
	if err != nil {
		t.Fatal(err)
	}
	if old != oldSession || len(a.Messages()) != 1 || a.Messages()[0].Content[0].Text != "restored" {
		t.Fatalf("resume = old %p messages %#v", old, a.Messages())
	}
	if _, err := a.ResumeSession(nil); err == nil {
		t.Fatal("nil session resumed")
	}
}

func TestToolHookCanDeny(t *testing.T) {
	reg := extension.NewRegistry()
	called := false
	_ = reg.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "echo"}, Source: "test", Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
		called = true
		return extension.ToolResult{}, nil
	}})
	reg.On("tool_call", "test", func(context.Context, map[string]any) (map[string]any, error) {
		return map[string]any{"denied": true, "reason": "blocked"}, nil
	})
	provider := &fakeProvider{}
	a, _ := New(Config{Provider: provider, Registry: reg, Model: "fake"})
	if err := a.Prompt(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("denied tool executed")
	}
	if got := a.Messages()[2].Content[0].Text; got != "blocked" {
		t.Fatalf("result = %q", got)
	}
}

func TestContextAndStatusLifecycleHooks(t *testing.T) {
	provider := &recordingProvider{}
	registry := extension.NewRegistry()
	var lifecycle []string
	registry.On("agent_start", "test", func(context.Context, map[string]any) (map[string]any, error) {
		lifecycle = append(lifecycle, "start")
		return nil, nil
	})
	registry.On("context", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
		messages, _ := decodeHookMessages(event["messages"])
		messages = append(messages, model.TextMessage("user", "injected"))
		return map[string]any{"messages": messages}, nil
	})
	a, err := New(Config{Provider: provider, Registry: registry, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "original", nil); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(lifecycle, []string{"start"}) {
		t.Fatalf("lifecycle=%#v", lifecycle)
	}
	if got := provider.requests[0].Messages[len(provider.requests[0].Messages)-1].Content[0].Text; got != "injected" {
		t.Fatalf("request message=%q", got)
	}
}

func TestAgentErrorHook(t *testing.T) {
	provider := &errorProvider{err: errors.New("provider failed")}
	registry := extension.NewRegistry()
	var message string
	registry.On("agent_error", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
		message, _ = event["message"].(string)
		return nil, nil
	})
	a, err := New(Config{Provider: provider, Registry: registry, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "go", nil); err == nil {
		t.Fatal("prompt succeeded")
	}
	if message != "provider failed" {
		t.Fatalf("message=%q", message)
	}
}

type errorProvider struct{ err error }

func (p *errorProvider) Stream(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
	return model.Response{}, p.err
}

func TestQueuedProviderSwitchAppliesAfterToolTurn(t *testing.T) {
	oldProvider := &queueTestProvider{started: make(chan struct{}), release: make(chan struct{})}
	close(oldProvider.release)
	registry := extension.NewRegistry()
	next := &recordingProvider{}
	var agentRef *Agent
	if err := registry.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "switch"}, Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
		return extension.ToolResult{}, agentRef.QueueProviderSwitch("next", next, "next-model", 999)
	}}); err != nil {
		t.Fatal(err)
	}
	provider := &switchToolProvider{}
	store, err := session.New(t.TempDir(), "/work", "old", "old-model")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a, err := New(Config{Provider: provider, ProviderName: "old", Registry: registry, Session: store, Model: "old-model"})
	if err != nil {
		t.Fatal(err)
	}
	agentRef = a
	if err := a.Prompt(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if len(next.requests) != 1 || next.requests[0].Model != "next-model" {
		t.Fatalf("next requests=%#v", next.requests)
	}
	if len(store.UsageEntries) != 2 || store.UsageEntries[0].Provider != "old" || store.UsageEntries[0].Model != "old-model" || store.UsageEntries[1].Provider != "next" || store.UsageEntries[1].Model != "next-model" {
		t.Fatalf("usage attribution=%#v", store.UsageEntries)
	}
}

type switchToolProvider struct{ calls int }

func (p *switchToolProvider) Stream(_ context.Context, request model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls == 1 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "1", Name: "switch", Arguments: json.RawMessage(`{}`)}}}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}}, nil
}

type retryProvider struct {
	calls       int
	failures    int
	emitOnError bool
}

func (p *retryProvider) Stream(_ context.Context, _ model.Request, emit func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls <= p.failures {
		if p.emitOnError {
			emit(model.StreamEvent{Type: "text_delta", Text: "partial"})
		}
		return model.Response{}, &model.ProviderError{Message: "overloaded", StatusCode: 529, Code: "overloaded_error"}
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "ok"}}, StopReason: "end_turn"}, nil
}

func TestPromptRetriesTransientProviderErrors(t *testing.T) {
	provider := &retryProvider{failures: 2}
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "m", Retry: RetryConfig{MaxAttempts: 3, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond}})
	if err != nil {
		t.Fatal(err)
	}
	var retries []Event
	if err := a.Prompt(context.Background(), "go", func(event Event) {
		if event.Type == "provider_retry" {
			retries = append(retries, event)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 3 || len(retries) != 2 {
		t.Fatalf("calls=%d retries=%#v", provider.calls, retries)
	}
	if retries[0].Attempt != 2 || retries[1].Attempt != 3 || retries[0].MaxAttempts != 3 {
		t.Fatalf("retries=%#v", retries)
	}
}

func TestPromptDoesNotRetryAfterStreamOutput(t *testing.T) {
	provider := &retryProvider{failures: 1, emitOnError: true}
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "m", Retry: RetryConfig{MaxAttempts: 3, BaseDelay: time.Nanosecond, MaxDelay: time.Nanosecond}})
	if err != nil {
		t.Fatal(err)
	}
	err = a.Prompt(context.Background(), "go", func(Event) {})
	if err == nil || provider.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, provider.calls)
	}
}

func TestPromptRetryBackoffHonorsCancellation(t *testing.T) {
	provider := &retryProvider{failures: 10}
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "m", Retry: RetryConfig{MaxAttempts: 3, BaseDelay: time.Hour, MaxDelay: time.Hour}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err = a.Prompt(ctx, "go", func(event Event) {
		if event.Type == "provider_retry" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || provider.calls != 1 {
		t.Fatalf("err=%v calls=%d", err, provider.calls)
	}
}

func TestDelegationToolsUseConfiguredDefaults(t *testing.T) {
	a, err := New(Config{
		Provider: &fakeProvider{}, ProviderName: "openrouter", Registry: extension.NewRegistry(),
		Model: "anthropic/claude-test", ExploreModel: " openai-codex/gpt-explore ",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"run_subagent":     "openrouter/anthropic/claude-test",
		"explore_codebase": "openai-codex/gpt-explore",
	}
	for name, expected := range want {
		call := model.Block{Name: name, Arguments: json.RawMessage(`{"prompt":"inspect"}`)}
		a.applyDelegationModelDefault(&call)
		var arguments map[string]any
		if err := json.Unmarshal(call.Arguments, &arguments); err != nil {
			t.Fatal(err)
		}
		if arguments["model"] != expected {
			t.Fatalf("%s model = %#v, want %q", name, arguments["model"], expected)
		}
	}
	explicit := model.Block{Name: "explore_codebase", Arguments: json.RawMessage(`{"tasks":[{"task":"inspect"}],"model":"anthropic/custom"}`)}
	a.applyDelegationModelDefault(&explicit)
	if !strings.Contains(string(explicit.Arguments), `"anthropic/custom"`) {
		t.Fatalf("explicit provider-qualified model changed: %s", explicit.Arguments)
	}
	unqualified := model.Block{Name: "run_subagent", Arguments: json.RawMessage(`{"prompt":"inspect","model":"gpt-custom"}`)}
	a.applyDelegationModelDefault(&unqualified)
	if !strings.Contains(string(unqualified.Arguments), `"openrouter/gpt-custom"`) {
		t.Fatalf("unqualified model did not stay on current provider: %s", unqualified.Arguments)
	}
	perTask := model.Block{Name: "explore_codebase", Arguments: json.RawMessage(`{"tasks":[{"task":"one","model":"gpt-task"},{"task":"two","model":"anthropic/claude-task"}]}`)}
	a.applyDelegationModelDefault(&perTask)
	if !strings.Contains(string(perTask.Arguments), `"openrouter/gpt-task"`) || !strings.Contains(string(perTask.Arguments), `"anthropic/claude-task"`) {
		t.Fatalf("per-task models not resolved safely: %s", perTask.Arguments)
	}
	roleCall := model.Block{Name: "run_subagent", Arguments: json.RawMessage(`{"prompt":"inspect","role":"reviewer"}`)}
	a.applyDelegationModelDefault(&roleCall)
	if strings.Contains(string(roleCall.Arguments), `"model"`) {
		t.Fatalf("role model mapping was shadowed: %s", roleCall.Arguments)
	}
	roleExplore := model.Block{Name: "explore_codebase", Arguments: json.RawMessage(`{"tasks":[{"task":"one","role":"researcher"}]}`)}
	a.applyDelegationModelDefault(&roleExplore)
	if strings.Contains(string(roleExplore.Arguments), `"model"`) {
		t.Fatalf("task role model mapping was shadowed: %s", roleExplore.Arguments)
	}
	mixedExplore := model.Block{Name: "explore_codebase", Arguments: json.RawMessage(`{"tasks":[{"task":"role","role":"researcher"},{"task":"plain"}]}`)}
	a.applyDelegationModelDefault(&mixedExplore)
	var mixedArgs struct {
		Tasks []map[string]any `json:"tasks"`
	}
	if err := json.Unmarshal(mixedExplore.Arguments, &mixedArgs); err != nil {
		t.Fatal(err)
	}
	if mixedArgs.Tasks[0]["model"] != nil || mixedArgs.Tasks[1]["model"] != "openai-codex/gpt-explore" {
		t.Fatalf("mixed role defaults = %s", mixedExplore.Arguments)
	}
	ordinary := model.Block{Name: "read", Arguments: json.RawMessage(`{"path":"x"}`)}
	a.applyDelegationModelDefault(&ordinary)
	if string(ordinary.Arguments) != `{"path":"x"}` {
		t.Fatalf("ordinary tool changed: %s", ordinary.Arguments)
	}
}

type progressUpdateProvider struct{ calls int }

func (p *progressUpdateProvider) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls == 1 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "progress-1", Name: "progress", Arguments: json.RawMessage(`{}`)}}}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
}

func TestToolUpdateModeIsEmittedToFrontends(t *testing.T) {
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{
		Definition: model.ToolDefinition{Name: "progress"},
		UpdateMode: "replace",
		Execute: func(_ context.Context, _ json.RawMessage, update func(string)) (extension.ToolResult, error) {
			update("first")
			update("second")
			return extension.ToolResult{Content: "done"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Provider: &progressUpdateProvider{}, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var updates []Event
	if err := a.Prompt(context.Background(), "go", func(event Event) {
		if event.Type == "tool_update" {
			updates = append(updates, event)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 2 || updates[0].ToolUpdateMode != "replace" || updates[1].ToolUpdateMode != "replace" || updates[1].Text != "second" {
		t.Fatalf("updates = %#v", updates)
	}
}

type benchmarkProvider struct {
	calls   int
	cost    *float64
	block   bool
	started chan struct{}
}

func (p *benchmarkProvider) Stream(ctx context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.started != nil {
		close(p.started)
	}
	if p.block {
		<-ctx.Done()
		return model.Response{}, ctx.Err()
	}
	content := []model.Block{{Type: "text", Text: "done"}}
	stop := "end_turn"
	if p.calls == 1 {
		content, stop = []model.Block{{Type: "tool_use", ID: "1", Name: "echo", Arguments: json.RawMessage(`{}`)}}, "tool_use"
	}
	return model.Response{Content: content, StopReason: stop, InputTokens: 10, OutputTokens: 2, CostUSD: p.cost}, nil
}

func benchmarkRegistry(t *testing.T) *extension.Registry {
	t.Helper()
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "echo", InputSchema: map[string]any{"type": "object"}}, Source: "test", Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
		return extension.ToolResult{Content: "ok"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestPromptMaxTurnsEmitsCumulativeRunEnd(t *testing.T) {
	cost := 0.25
	provider := &benchmarkProvider{cost: &cost}
	runner, err := New(Config{Provider: provider, ProviderName: "anthropic", Registry: benchmarkRegistry(t), Model: "test", MaxTurns: 1,
		SessionInfo: SessionInfo{NotchVersion: "test", WorkspaceTrusted: true}})
	if err != nil {
		t.Fatal(err)
	}
	var events []Event
	err = runner.Prompt(context.Background(), "go", func(event Event) { events = append(events, event) })
	if !errors.Is(err, ErrMaxTurns) {
		t.Fatalf("error = %v, want ErrMaxTurns", err)
	}
	if provider.calls != 1 {
		t.Fatalf("provider calls = %d, want 1", provider.calls)
	}
	if len(events) < 2 || events[0].Type != "session_start" {
		t.Fatalf("events = %#v", events)
	}
	end := events[len(events)-1]
	if end.Type != "run_end" || end.StopReason != "max_turns" || end.NumTurns != 1 || end.Usage == nil || end.Usage.InputTokens != 10 || end.TotalCostUSD == nil || *end.TotalCostUSD != cost || end.FinalAssistant != "" {
		t.Fatalf("run_end = %#v", end)
	}
}

func TestPromptMaxCostAndUnknownPricing(t *testing.T) {
	cost := 1.25
	for _, tc := range []struct {
		name   string
		cost   *float64
		want   error
		reason string
	}{
		{"limit", &cost, ErrMaxCost, "max_cost"}, {"unknown", nil, ErrPricingUnknown, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &benchmarkProvider{cost: tc.cost}
			runner, err := New(Config{Provider: provider, Registry: benchmarkRegistry(t), Model: "unknown", MaxCostUSD: 1})
			if err != nil {
				t.Fatal(err)
			}
			var end Event
			err = runner.Prompt(context.Background(), "go", func(event Event) {
				if event.Type == "run_end" {
					end = event
				}
			})
			if !errors.Is(err, tc.want) || end.StopReason != tc.reason {
				t.Fatalf("error = %v, run_end = %#v", err, end)
			}
			if tc.cost == nil && (end.CostKnown == nil || *end.CostKnown || end.PricingError != "price_unknown") {
				t.Fatalf("unknown-price run_end = %#v", end)
			}
		})
	}
}

func TestPromptCancellationStillEmitsRunEnd(t *testing.T) {
	provider := &benchmarkProvider{block: true, started: make(chan struct{})}
	runner, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var events []Event
	done := make(chan error, 1)
	go func() { done <- runner.Prompt(ctx, "go", func(event Event) { events = append(events, event) }) }()
	<-provider.started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if end := events[len(events)-1]; end.Type != "run_end" || end.StopReason != "canceled" {
		t.Fatalf("events = %#v", events)
	}
}

func TestPromptIdleTimeoutEmitsErrorRunEnd(t *testing.T) {
	provider := &benchmarkProvider{block: true, started: make(chan struct{})}
	runner, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "test", IdleTimeout: 5 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var end Event
	err = runner.Prompt(context.Background(), "go", func(event Event) {
		if event.Type == "run_end" {
			end = event
		}
	})
	if !errors.Is(err, ErrIdleTimeout) || end.StopReason != "error" {
		t.Fatalf("error = %v, run_end = %#v", err, end)
	}
}

// The second response deliberately attempts the underlying name even when it
// was excluded/inactive, proving discovery cannot grant execution permission.
type discoveryProvider struct{ requests []model.Request }

func (p *discoveryProvider) Stream(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.requests = append(p.requests, req)
	switch len(p.requests) {
	case 1:
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "search", Name: mcp.DiscoveryToolName, Arguments: json.RawMessage(`{"query":"echo"}`)}}}, nil
	case 2:
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: "remote", Name: "mcp__demo__echo", Arguments: json.RawMessage(`{"value":42}`)}}}, nil
	default:
		return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}}, nil
	}
}

func TestMCPDiscoveryUsesNormalExecutionAndPolicies(t *testing.T) {
	for _, mode := range []string{"allowed", "hook-denied", "excluded", "inactive"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var request struct {
					ID     int64           `json:"id"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				var result any
				switch request.Method {
				case "initialize":
					result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}}
				case "notifications/initialized":
					w.WriteHeader(http.StatusAccepted)
					return
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "echo", "description": "Echo input", "inputSchema": map[string]any{"type": "object"}}}}
				case "tools/call":
					calls.Add(1)
					var params struct {
						Name      string         `json:"name"`
						Arguments map[string]int `json:"arguments"`
					}
					if err := json.Unmarshal(request.Params, &params); err != nil || params.Name != "echo" || params.Arguments["value"] != 42 {
						t.Errorf("params=%s err=%v", request.Params, err)
					}
					result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "echoed"}}}
				default:
					t.Errorf("unexpected MCP method %s", request.Method)
					w.WriteHeader(400)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
			}))
			defer server.Close()
			registry := extension.NewRegistry()
			manager, err := mcp.ConnectConfigured(context.Background(), mcp.Config{MCPServers: map[string]mcp.ServerConfig{"demo": {URL: server.URL}}}, registry)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			if mode == "excluded" {
				registry.RemoveTools([]string{"mcp__demo__echo"})
			}
			if mode == "inactive" {
				registry.SetActiveTools([]string{mcp.DiscoveryToolName})
			}
			var intercepted, executed bool
			registry.On("tool_call", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
				if event["name"] == "mcp__demo__echo" {
					intercepted = true
					if mode == "hook-denied" {
						return map[string]any{"denied": true, "reason": "blocked"}, nil
					}
				}
				return nil, nil
			})
			registry.On("tool_execution_end", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
				if event["name"] == "mcp__demo__echo" {
					executed = true
				}
				return nil, nil
			})
			provider := &discoveryProvider{}
			a, err := New(Config{Provider: provider, Registry: registry, Model: "fake"})
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Prompt(context.Background(), "find and call echo", func(e Event) {
				if e.Type == "session_start" && !reflect.DeepEqual(e.SessionInfo.Tools, []string{mcp.DiscoveryToolName}) {
					t.Errorf("initial tools=%v", e.SessionInfo.Tools)
				}
			}); err != nil {
				t.Fatal(err)
			}
			if len(provider.requests) != 3 {
				t.Fatalf("requests=%d", len(provider.requests))
			}
			if len(provider.requests[0].Tools) != 1 {
				t.Fatal("deferred schema leaked into initial request")
			}
			wantSchemas := 2
			if mode == "excluded" || mode == "inactive" {
				wantSchemas = 1
			}
			if len(provider.requests[1].Tools) != wantSchemas {
				t.Fatalf("discovered schemas=%v", provider.requests[1].Tools)
			}
			wantCall := mode == "allowed"
			if (calls.Load() == 1) != wantCall || executed != wantCall || !intercepted {
				t.Fatalf("calls=%d executed=%v intercepted=%v", calls.Load(), executed, intercepted)
			}
		})
	}
}

type repeatedSkillProvider struct{ calls int }

func (p *repeatedSkillProvider) Stream(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	if p.calls%3 != 0 {
		return model.Response{Content: []model.Block{{Type: "tool_use", ID: fmt.Sprint(p.calls), Name: "skill", Arguments: json.RawMessage(`{"name":"test"}`)}}, StopReason: "tool_use"}, nil
	}
	return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
}

func TestSkillDeduplicationUsesFilteredContext(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		filter        bool
		dedup         bool
	}{
		{"retained", "instructions", false, true},
		{"context hook removed", "instructions", true, false},
		{"context truncated", strings.Repeat("instructions ", 2000), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			registry := extension.NewRegistry()
			catalog := &resources.Catalog{Skills: map[string]resources.Skill{"test": {Name: "test", Content: tt.content}}}
			if _, err := catalog.RegisterSkillTool(registry); err != nil {
				t.Fatal(err)
			}
			if tt.filter {
				registry.On("context", "test", func(_ context.Context, event map[string]any) (map[string]any, error) {
					event["messages"] = []model.Message{model.TextMessage("user", "continue")}
					return event, nil
				})
			}
			a, err := New(Config{Provider: &repeatedSkillProvider{}, Registry: registry, Model: "fake"})
			if err != nil {
				t.Fatal(err)
			}
			assertLoads := func() {
				t.Helper()
				var results []string
				for _, message := range a.Messages() {
					for _, block := range message.Content {
						if block.Type == "tool_result" {
							results = append(results, block.Text)
						}
					}
				}
				if len(results) != 2 || results[0] != tt.content {
					t.Fatalf("expected first full load and second result; got %d results", len(results))
				}
				if got := strings.Contains(results[1], "already loaded"); got != tt.dedup {
					t.Fatalf("second load dedup=%v want %v", got, tt.dedup)
				}
				if !tt.dedup && results[1] != tt.content {
					t.Fatal("missing reloaded instructions")
				}
			}
			if err := a.Prompt(context.Background(), "load twice", nil); err != nil {
				t.Fatal(err)
			}
			assertLoads()
			a.mu.Lock()
			err = a.applyCompactionLocked("Prior skill load summarized", nil, false)
			a.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Prompt(context.Background(), "load twice after compaction", nil); err != nil {
				t.Fatal(err)
			}
			assertLoads()
			if _, err := a.ResetConversation(nil); err != nil {
				t.Fatal(err)
			}
			if err := a.Prompt(context.Background(), "load twice after reset", nil); err != nil {
				t.Fatal(err)
			}
			assertLoads()
		})
	}
}

func TestHumanQueueWinsOverAutomaticHookFollowUp(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	provider := &queueTestProvider{started: started, release: release}
	registry := extension.NewRegistry()
	hookCalls := 0
	registry.On("agent_end", "test", func(context.Context, map[string]any) (map[string]any, error) {
		hookCalls++
		if hookCalls == 1 {
			return map[string]any{"follow_up": "automatic continuation"}, nil
		}
		return nil, nil
	})
	a, err := New(Config{Provider: provider, Registry: registry, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Prompt(context.Background(), "initial", nil) }()
	<-started
	if _, err := a.FollowUp("human message"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	requests := append([]model.Request(nil), provider.requests...)
	provider.mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	last := requests[1].Messages[len(requests[1].Messages)-1].Content[0].Text
	if last != "human message" {
		t.Fatalf("next message = %q, want human message", last)
	}
}

func TestCanceledPromptRunsRunEndHook(t *testing.T) {
	started := make(chan struct{})
	provider := &benchmarkProvider{block: true, started: started}
	registry := extension.NewRegistry()
	var event map[string]any
	registry.On("run_end", "test", func(_ context.Context, got map[string]any) (map[string]any, error) {
		event = got
		return nil, nil
	})
	a, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Prompt(ctx, "go", nil) }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v", err)
	}
	if event == nil || event["stop_reason"] != "canceled" {
		t.Fatalf("run_end hook event = %#v", event)
	}
}

type stopHookProvider struct{ calls int }

func (p *stopHookProvider) Stream(context.Context, model.Request, func(model.StreamEvent)) (model.Response, error) {
	p.calls++
	return model.Response{Content: []model.Block{{Type: "text", Text: "unexpected"}}}, nil
}

func TestBeforeAgentStartCanStopWithoutProviderCall(t *testing.T) {
	provider := &stopHookProvider{}
	registry := extension.NewRegistry()
	registry.On("before_agent_start", "test", func(context.Context, map[string]any) (map[string]any, error) {
		return map[string]any{"stop": true, "stop_reason": "bounded_work"}, nil
	})
	a, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var end Event
	if err := a.Prompt(context.Background(), "work", func(event Event) {
		if event.Type == "run_end" {
			end = event
		}
	}); err != nil {
		t.Fatal(err)
	}
	if provider.calls != 0 || end.StopReason != "bounded_work" {
		t.Fatalf("provider calls = %d, run end = %#v", provider.calls, end)
	}
}

func TestDeniedToolEmitsObservationalHook(t *testing.T) {
	registry := extension.NewRegistry()
	registry.On("tool_call", "deny", func(context.Context, map[string]any) (map[string]any, error) {
		return map[string]any{"denied": true, "reason": "permission missing"}, nil
	})
	var denied map[string]any
	registry.On("tool_denied", "observe", func(_ context.Context, event map[string]any) (map[string]any, error) {
		denied = event
		return nil, nil
	})
	provider := &benchmarkProvider{}
	a, err := New(Config{Provider: provider, Registry: registry, Model: "test", MaxTurns: 1})
	if err != nil {
		t.Fatal(err)
	}
	// parallelToolProvider's first response requests tools. The normal max-turn
	// stop after that response is enough for this hook-level assertion.
	_ = a.Prompt(context.Background(), "work", nil)
	if denied == nil || denied["reason"] != "permission missing" {
		t.Fatalf("tool_denied event = %#v", denied)
	}
}

func TestMaxTokensWithoutToolCallContinuesAutomatically(t *testing.T) {
	calls := 0
	provider := providerFunc(func(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
		calls++
		switch calls {
		case 1:
			if req.MaxTokens != defaultMaxTokens {
				t.Fatalf("max tokens = %d, want %d", req.MaxTokens, defaultMaxTokens)
			}
			return model.Response{
				Content:      []model.Block{{Type: "thinking", Text: "still working"}},
				StopReason:   "max_tokens",
				OutputTokens: 8192,
			}, nil
		case 2:
			last := req.Messages[len(req.Messages)-1]
			if last.Role != "user" || len(last.Content) != 1 || last.Content[0].Type != "text" || last.Content[0].Text != maxTokensContinuationMessage {
				t.Fatalf("continuation message = %#v", last)
			}
			return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
		default:
			t.Fatalf("provider calls = %d, want 2", calls)
			return model.Response{}, nil
		}
	})
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var end Event
	var continuation Event
	if err := a.Prompt(context.Background(), "start", func(event Event) {
		if event.Type == "max_tokens_continue" {
			continuation = event
		}
		if event.Type == "run_end" {
			end = event
		}
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}
	if continuation.Text == "" || continuation.Attempt != 1 || continuation.MaxAttempts != maxConsecutiveTokenContinuations {
		t.Fatalf("continuation event = %#v", continuation)
	}
	if end.StopReason != "end_turn" || end.NumTurns != 2 || end.FinalAssistant != "done" || end.Usage == nil || end.Usage.OutputTokens != 8192 {
		t.Fatalf("run_end = %#v", end)
	}
}

func TestRepeatedMaxTokensStopsAfterBoundedContinuations(t *testing.T) {
	calls := 0
	provider := providerFunc(func(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
		calls++
		return model.Response{Content: []model.Block{{Type: "thinking", Text: "still working"}}, StopReason: "max_tokens"}, nil
	})
	a, err := New(Config{Provider: provider, Registry: extension.NewRegistry(), Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	var continuations int
	var end Event
	err = a.Prompt(context.Background(), "start", func(event Event) {
		if event.Type == "max_tokens_continue" {
			continuations++
		}
		if event.Type == "run_end" {
			end = event
		}
	})
	if !errors.Is(err, ErrMaxTokenContinuations) {
		t.Fatalf("error = %v, want ErrMaxTokenContinuations", err)
	}
	if calls != maxConsecutiveTokenContinuations+1 || continuations != maxConsecutiveTokenContinuations {
		t.Fatalf("provider calls = %d, continuation events = %d", calls, continuations)
	}
	if end.StopReason != "error" || end.NumTurns != calls {
		t.Fatalf("run_end = %#v", end)
	}
}

func TestInvalidStreamedToolCallRecoversInSameSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		arguments  json.RawMessage
		stopReason string
	}{
		{name: "cut off", arguments: json.RawMessage(`{"value":"unfinished`)},
		{name: "max tokens", arguments: json.RawMessage(`{"value":"unfinished`), stopReason: "max_tokens"},
		{name: "max tokens before arguments", arguments: json.RawMessage{}, stopReason: "max_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			toolRan := false
			provider := providerFunc(func(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
				calls++
				switch calls {
				case 1:
					return model.Response{Content: []model.Block{{Type: "tool_use", ID: "broken", Name: "echo", Arguments: tc.arguments}}, StopReason: tc.stopReason}, nil
				case 2:
					last := req.Messages[len(req.Messages)-1]
					if len(last.Content) != 1 || !last.Content[0].IsError || !strings.Contains(last.Content[0].Text, "truncated or invalid JSON") {
						t.Fatalf("recovery tool result = %#v", last)
					}
					return model.Response{Content: []model.Block{{Type: "text", Text: "recovered"}}, StopReason: "end_turn"}, nil
				default:
					return model.Response{Content: []model.Block{{Type: "text", Text: "next prompt worked"}}, StopReason: "end_turn"}, nil
				}
			})
			registry := extension.NewRegistry()
			if err := registry.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "echo"}, Source: "test", Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
				toolRan = true
				return extension.ToolResult{Content: "unexpected"}, nil
			}}); err != nil {
				t.Fatal(err)
			}
			a, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
			if err != nil {
				t.Fatal(err)
			}
			var warning string
			if err := a.Prompt(context.Background(), "start", func(event Event) {
				if event.Type == "error" {
					warning = event.Text
				}
			}); err != nil {
				t.Fatal(err)
			}
			if toolRan {
				t.Fatal("invalid tool call was executed")
			}
			if tc.stopReason == "max_tokens" && !strings.Contains(warning, "token limit") {
				t.Fatalf("warning = %q", warning)
			}
			if err := a.Prompt(context.Background(), "try again", nil); err != nil {
				t.Fatalf("next prompt failed: %v", err)
			}
		})
	}
}

func TestEmptyStreamedToolCallArgumentsUseObject(t *testing.T) {
	calls := 0
	provider := providerFunc(func(_ context.Context, _ model.Request, _ func(model.StreamEvent)) (model.Response, error) {
		calls++
		if calls == 1 {
			return model.Response{Content: []model.Block{{Type: "tool_use", ID: "empty", Name: "empty", Arguments: json.RawMessage{}}}, StopReason: "tool_use"}, nil
		}
		return model.Response{Content: []model.Block{{Type: "text", Text: "done"}}, StopReason: "end_turn"}, nil
	})
	registry := extension.NewRegistry()
	if err := registry.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "empty"}, Source: "test", Execute: func(_ context.Context, args json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		if string(args) != `{}` {
			t.Fatalf("arguments = %q", args)
		}
		return extension.ToolResult{Content: "ok"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Provider: provider, Registry: registry, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "start", nil); err != nil {
		t.Fatal(err)
	}
}

func TestTemporaryConversationResetRotatesCacheKey(t *testing.T) {
	provider := &recordingProvider{}
	cfg := Config{Provider: provider, ProviderName: "opencode-go", Model: "kimi-k3.1-pro", Registry: extension.NewRegistry(), CacheRetention: "none"}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, prompt := range []string{"first", "follow-up"} {
		if err := a.Prompt(ctx, prompt, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.ResetConversation(nil); err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(ctx, "new conversation", nil); err != nil {
		t.Fatal(err)
	}
	other, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Prompt(ctx, "separate agent", nil); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	first, followup, reset, separate := provider.requests[0].CacheKey, provider.requests[1].CacheKey, provider.requests[2].CacheKey, provider.requests[3].CacheKey
	if first == "" || first != followup || reset == "" || reset == first || separate == "" || separate == first || separate == reset {
		t.Fatalf("unexpected cache keys: first=%q follow-up=%q reset=%q separate=%q", first, followup, reset, separate)
	}
}

func TestEffectiveThinkingTracksProviderWithoutChangingPreference(t *testing.T) {
	p := &recordingProvider{}
	var changes []string
	a, err := New(Config{
		Provider: p, ProviderName: "opencode-go", Registry: extension.NewRegistry(), Model: "kimi", ThinkingLevel: "off",
		OnThinkingChange: func(level string) { changes = append(changes, level) },
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantConfigured, wantEffective string) {
		t.Helper()
		configured, effective := a.ThinkingLevels()
		if configured != wantConfigured || effective != wantEffective {
			t.Fatalf("thinking levels = %q / %q, want %q / %q", configured, effective, wantConfigured, wantEffective)
		}
		var info *SessionInfo
		if err := a.Prompt(context.Background(), "ping", func(event Event) {
			if event.Type == "session_start" {
				info = event.SessionInfo
			}
		}); err != nil {
			t.Fatal(err)
		}
		if info == nil || info.ThinkingLevel != wantConfigured || info.EffectiveThinkingLevel != wantEffective {
			t.Fatalf("session info = %#v", info)
		}
	}
	check("off", model.ThinkingProviderDefault)
	if err := a.SetThinkingLevel("high"); err != nil {
		t.Fatal(err)
	}
	check("high", model.ThinkingProviderDefault)
	if err := a.QueueProviderSwitch("openrouter", p, "kimi", 0); err != nil {
		t.Fatal(err)
	}
	check("high", "high")
	if len(changes) != 1 || changes[0] != "high" || p.requests[len(p.requests)-1].ReasoningLevel != "high" {
		t.Fatalf("changes = %v, last request level = %q", changes, p.requests[len(p.requests)-1].ReasoningLevel)
	}
}

type overflowProvider struct {
	cost            *float64
	requests        []model.Request
	visible, repeat bool
}

func (p *overflowProvider) Stream(_ context.Context, r model.Request, send func(model.StreamEvent)) (model.Response, error) {
	p.requests = append(p.requests, r)
	if len(p.requests) == 1 || (p.repeat && len(p.requests) > 2) {
		if p.visible {
			send(model.StreamEvent{Type: "text_delta", Text: "partial"})
		}
		return model.Response{}, &model.ProviderError{StatusCode: 413, Message: "too large"}
	}
	return model.Response{CostUSD: p.cost, Content: model.TextMessage("assistant", "summary").Content, StopReason: "end_turn"}, nil
}
func TestOverflowRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		visible, repeat, disabled bool
		want                      int
		fail                      bool
	}{{"recover", false, false, false, 3, false}, {"once", false, true, false, 3, true}, {"visible", true, false, false, 1, true}, {"disabled", false, false, true, 1, true}} {
		t.Run(tc.name, func(t *testing.T) {
			p := &overflowProvider{visible: tc.visible, repeat: tc.repeat}
			a, err := New(Config{Provider: p, Registry: extension.NewRegistry(), Model: "m", Compaction: CompactionConfig{Enabled: !tc.disabled, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1}})
			if err != nil {
				t.Fatal(err)
			}
			a.messages = []model.Message{model.TextMessage("user", "old"), model.TextMessage("assistant", "answer")}
			starts := 0
			err = a.Prompt(context.Background(), "new", func(e Event) {
				if e.Type == "turn_start" {
					starts++
				}
				if e.Type == "compaction_start" && e.CompactionReason != "overflow" {
					t.Error(e.CompactionReason)
				}
			})
			if (err != nil) != tc.fail || len(p.requests) != tc.want || starts != 1 {
				t.Fatalf("err=%v calls=%d starts=%d", err, len(p.requests), starts)
			}
			if tc.want == 3 && !compactionSummaryMessage(p.requests[2].Messages[0]) {
				t.Fatal("did not rebuild request")
			}
		})
	}
}
func TestRejectTruncatedSummary(t *testing.T) {
	for _, reason := range []string{"max_tokens", "content_filter", "incomplete"} {
		reg := extension.NewRegistry()
		failed := false
		reg.On("session_compact_failed", "test", func(_ context.Context, e map[string]any) (map[string]any, error) {
			failed = e["reason"] == "manual" && e["error"] != ""
			return nil, nil
		})
		a, err := New(Config{Registry: reg, Provider: responseProvider{model.Response{StopReason: reason, Content: model.TextMessage("assistant", "partial").Content}}, Model: "m", Compaction: CompactionConfig{KeepRecentTokens: 1}})
		if err != nil {
			t.Fatal(err)
		}
		a.messages = []model.Message{model.TextMessage("user", "old"), model.TextMessage("assistant", "answer"), model.TextMessage("user", "new")}
		before := cloneMessages(a.messages)
		if err := a.Compact(context.Background(), "", false, nil); err == nil || !failed || !reflect.DeepEqual(a.messages, before) {
			t.Fatalf("err=%v failed=%v history=%v", err, failed, a.messages)
		}
	}
}
func TestTurnCompleteLuaStop(t *testing.T) {
	reg := extension.NewRegistry()
	dir := t.TempDir()
	m := luaext.NewManager(reg, nil)
	defer m.Close()
	if err := os.WriteFile(filepath.Join(dir, "stop.lua"), []byte(`notch.on("turn_complete",function(e) return {stop=#e.tools==3 and e.tools[1].is_error and e.total_usage.input_tokens==0} end)`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadDirs(dir); err != nil {
		t.Fatal(err)
	}
	p := &parallelToolProvider{}
	a, err := New(Config{Registry: reg, Provider: p, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "test", nil); err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 || len(a.messages) != 3 || len(a.messages[2].Content) != 3 {
		t.Fatalf("calls=%d messages=%v", p.calls, a.messages)
	}
}
func TestCancelToolBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reg := extension.NewRegistry()
	var started atomic.Int32
	if err := reg.RegisterTool(extension.Tool{Definition: model.ToolDefinition{Name: "parallel_test", InputSchema: map[string]any{"type": "object"}}, Execute: func(context.Context, json.RawMessage, func(string)) (extension.ToolResult, error) {
		started.Add(1)
		cancel()
		return extension.ToolResult{Content: "done"}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	calls := make([]model.Block, 20)
	for i := range calls {
		calls[i] = model.Block{ID: fmt.Sprint(i), Name: "parallel_test"}
	}
	ends := 0
	results := (&Agent{registry: reg}).executeTools(ctx, calls, func(e Event) {
		if e.Type == "tool_end" {
			ends++
		}
	})
	done := 0
	for i, r := range results {
		if r.call.ID != calls[i].ID {
			t.Fatal("reordered")
		}
		if !r.result.IsError {
			done++
		} else if r.result.Content != context.Canceled.Error() {
			t.Fatal(r.result)
		}
	}
	if done < 1 || done > 8 || done != int(started.Load()) || ends != len(calls) {
		t.Fatalf("done=%d started=%d ends=%d", done, started.Load(), ends)
	}
}

func TestOverflowChecksCompactionCostBeforeRetry(t *testing.T) {
	cost := 1.5
	for _, tc := range []struct {
		cost *float64
		want error
	}{{nil, ErrPricingUnknown}, {&cost, ErrMaxCost}} {
		p := &overflowProvider{cost: tc.cost}
		a, err := New(Config{Provider: p, Registry: extension.NewRegistry(), Model: "unknown", MaxCostUSD: 1, Compaction: CompactionConfig{Enabled: true, ContextWindow: 128000, ReserveTokens: 16384, KeepRecentTokens: 1}})
		if err != nil {
			t.Fatal(err)
		}
		a.messages = []model.Message{model.TextMessage("user", "old"), model.TextMessage("assistant", "answer")}
		var end Event
		err = a.Prompt(context.Background(), "new", func(e Event) {
			if e.Type == "run_end" {
				end = e
			}
		})
		if !errors.Is(err, tc.want) || len(p.requests) != 2 || !reflect.DeepEqual(end.TotalCostUSD, tc.cost) {
			t.Fatalf("err=%v requests=%d cost=%v", err, len(p.requests), end.TotalCostUSD)
		}
	}
}
