package openrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/trobrock/notch/internal/model"
)

func TestOpenCodeGoListsPublicChatModels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/inference/go/v1/models" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-OpenCode-Session") != "" || r.UserAgent() != "notch/test" {
			t.Error("catalog request should identify Notch without a secret or conversation ID")
		}
		fmt.Fprint(w, `{"data":[
			{"id":"kimi-k3.1-pro","name":"Kimi K3.1 Pro","type":"chat","limit":{"context":1048576},"capabilities":{"reasoning":{"supported":true}}},
			{"id":"gpt-6-luna","type":"chat","recommended_api":"responses"},
			{"id":"emb","type":"embedding"},
			{"id":"dec","type":"decision"},
			{"type":"chat"}
		]}`)
	}))
	defer server.Close()
	p := NewOpenCodeGo(OpenCodeGoConfig{APIKey: "unused", BaseURL: server.URL + "/inference/go/", UserAgent: "notch/test"})
	got, err := p.ListModels(context.Background())
	want := []model.ModelInfo{{ID: "kimi-k3.1-pro", Name: "Kimi K3.1 Pro", ContextWindow: 1048576, Reasoning: true}, {ID: "gpt-6-luna"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ListModels = %+v, %v; want %+v", got, err, want)
	}
}

func TestOpenCodeGoStreamsToolTurnsWithStableSession(t *testing.T) {
	type request struct {
		session string
		body    wireRequest
	}
	requests := make(chan request, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/openai/v1/chat/completions" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer go-key" || r.UserAgent() != "notch/test" || r.Header.Get("X-Title") != "" {
			t.Error("inference request should authenticate and identify Notch, without OpenRouter headers")
		}
		var body wireRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("invalid request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request{r.Header.Get("X-OpenCode-Session"), body}
		w.Header().Set("Content-Type", "text/event-stream")
		if len(body.Messages) == 1 {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning":"Other representation.","reasoning_content":"Check the ","tool_calls":[{"index":0,"id":"call_1","function":{"name":"read","arguments":"{"}}]}}]}`+"\n\n")
			fmt.Fprint(w, `data: {"choices":[{"delta":{"reasoning_content":"file.","tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Done.\"},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":8,\"cost\":0.21}}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	p := NewOpenCodeGo(OpenCodeGoConfig{APIKey: "go-key", BaseURL: server.URL, UserAgent: "notch/test"})
	req := model.Request{Model: "kimi-k3.1-pro", CacheKey: "notch-first", CacheRetention: "none", ReasoningLevel: "medium", MaxTokens: 512,
		Messages: []model.Message{model.TextMessage("user", "Read the file")},
		Tools:    []model.ToolDefinition{{Name: "read", InputSchema: map[string]any{"type": "object"}}}}
	ctx := context.Background()
	first, err := p.Stream(ctx, req, nil)
	if err != nil || first.StopReason != "tool_use" || len(first.Content) != 2 || first.Content[1].ID != "call_1" {
		t.Fatalf("first Stream = %+v, %v", first, err)
	}
	firstRequest := <-requests
	if body := firstRequest.body; body.Reasoning != nil || body.SessionID != "" || body.PromptCacheKey != "" || !body.StreamOptions.IncludeUsage || len(body.Tools) != 1 || body.MaxTokens != 512 {
		t.Fatalf("unexpected inference body: %+v", body)
	}
	req.Messages = append(req.Messages, model.Message{Role: "assistant", Content: first.Content}, model.Message{Role: "user", Content: []model.Block{{Type: "tool_result", ToolUseID: "call_1", Text: "file contents"}}})
	second, err := p.Stream(ctx, req, nil)
	if err != nil || len(second.Content) != 1 || second.Content[0].Text != "Done." || second.InputTokens != 17 || second.OutputTokens != 8 || second.CostUSD != nil {
		t.Fatalf("second Stream = %+v, %v", second, err)
	}
	secondRequest := <-requests
	if msgs := secondRequest.body.Messages; len(msgs) != 3 || msgs[1].ReasoningContent != "Check the file." || len(msgs[1].ToolCalls) != 1 || msgs[2].ToolCallID != "call_1" {
		t.Fatalf("unexpected tool continuation: %+v", msgs)
	}
	req.CacheKey, req.Model = "notch-second", "glm-5.4"
	if _, err := p.Stream(ctx, req, nil); err != nil {
		t.Fatal(err)
	}
	thirdRequest := <-requests
	if firstRequest.session != "notch-first" || secondRequest.session != firstRequest.session || thirdRequest.session != "notch-second" {
		t.Fatalf("session IDs: %q, %q, %q", firstRequest.session, secondRequest.session, thirdRequest.session)
	}
	if thirdRequest.body.Messages[1].ReasoningContent != "" {
		t.Fatal("sent Kimi's reasoning to GLM")
	}
	req.CacheKey = ""
	if _, err := p.Stream(ctx, req, nil); err == nil || !strings.Contains(err.Error(), "opencode-go: a conversation session ID is required") {
		t.Fatalf("missing session: %v", err)
	}
}

func TestOpenCodeGoDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("redirect target was contacted")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer gateway.Close()
	p := NewOpenCodeGo(OpenCodeGoConfig{BaseURL: gateway.URL, APIKey: "private", HTTPClient: gateway.Client()})
	if _, err := p.Stream(context.Background(), model.Request{CacheKey: "test"}, nil); err == nil || !strings.Contains(err.Error(), "opencode-go: HTTP 307") {
		t.Fatalf("redirect error = %v", err)
	}
	p = NewOpenCodeGo(OpenCodeGoConfig{BaseURL: "http://example.invalid", APIKey: "private"})
	if _, err := p.Stream(context.Background(), model.Request{CacheKey: "test"}, nil); err == nil || !strings.Contains(err.Error(), "requires HTTPS") {
		t.Fatalf("insecure endpoint error = %v", err)
	}
}

func TestOpenCodeGoRejectsIncompleteToolTurns(t *testing.T) {
	const valid = `{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"read","arguments":"{}"}}]}`
	for _, tc := range []struct{ name, delta, finish string }{
		{"no finish", valid, "null"},
		{"error finish", valid, `"content_filter"`},
		{"no calls", `{}`, `"tool_calls"`},
		{"no ID", `{"tool_calls":[{"index":0,"function":{"name":"read","arguments":"{}"}}]}`, `"tool_calls"`},
		{"no name", `{"tool_calls":[{"index":0,"id":"call_1","function":{"arguments":"{}"}}]}`, `"tool_calls"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s,\"finish_reason\":%s}]}\n\ndata: [DONE]\n\n", tc.delta, tc.finish)
			}))
			defer server.Close()
			p := NewOpenCodeGo(OpenCodeGoConfig{BaseURL: server.URL})
			response, err := p.Stream(context.Background(), model.Request{CacheKey: "test"}, nil)
			if err == nil || !strings.HasPrefix(err.Error(), "opencode-go:") || len(response.Content) != 0 {
				t.Fatalf("Stream returned %+v, %v instead of an error without content", response, err)
			}
		})
	}
}
