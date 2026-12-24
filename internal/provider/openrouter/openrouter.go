package openrouter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/trobrock/notch/internal/model"
)

const defaultBaseURL = "https://openrouter.ai/api/v1"

// Config configures an OpenRouter provider.
type Config struct {
	APIKey     string
	BaseURL    string
	HTTPClient *http.Client
	AppName    string
	Referer    string
}

type provider struct {
	apiKey       string
	baseURL      string
	httpClient   *http.Client
	appName      string
	referer      string
	goCatalogURL string
	userAgent    string
}

var _ model.DiscoverableProvider = (*provider)(nil)

// New returns a provider backed by OpenRouter's Chat Completions API.
func New(cfg Config) model.Provider {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	return &provider{
		apiKey: cfg.APIKey, baseURL: baseURL, httpClient: client,
		appName: cfg.AppName, referer: cfg.Referer,
	}
}

type wireRequest struct {
	Model                string                  `json:"model"`
	Messages             []wireMessage           `json:"messages"`
	Tools                []wireTool              `json:"tools,omitempty"`
	MaxTokens            int                     `json:"max_tokens,omitempty"`
	Reasoning            *wireReasoning          `json:"reasoning,omitempty"`
	Stream               bool                    `json:"stream"`
	StreamOptions        streamOptions           `json:"stream_options"`
	SessionID            string                  `json:"session_id,omitempty"`
	PromptCacheKey       string                  `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention string                  `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   *wirePromptCacheOptions `json:"prompt_cache_options,omitempty"`
}

type wirePromptCacheOptions struct {
	Mode string `json:"mode"`
}

type wireReasoning struct {
	Effort string `json:"effort"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireMessage struct {
	Role             string         `json:"role"`
	Content          any            `json:"content"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireCallFunction `json:"function"`
}

type wireCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type         string            `json:"type"`
	Function     wireToolFunction  `json:"function"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireCacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

type wireTextBlock struct {
	Type         string            `json:"type"`
	Text         string            `json:"text"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

type wireToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

func validReasoningLevel(level string) bool {
	switch level {
	case "", "off", "minimal", "low", "medium", "high", "xhigh":
		return true
	default:
		return false
	}
}

func reasoningForLevel(level string) *wireReasoning {
	if level == "" || level == "off" || !validReasoningLevel(level) {
		return nil
	}
	return &wireReasoning{Effort: level}
}

func openRouterExplicitCache(modelID, retention string) *wireCacheControl {
	if retention != "short" && retention != "long" {
		return nil
	}
	id := strings.ToLower(modelID)
	explicit := strings.HasPrefix(id, "anthropic/") || strings.HasPrefix(id, "~anthropic/") ||
		strings.Contains(id, "qwen3-max") || strings.Contains(id, "qwen-plus") ||
		strings.Contains(id, "qwen3.6-plus") || strings.Contains(id, "qwen3-coder-plus") ||
		strings.Contains(id, "qwen3-coder-flash") || strings.Contains(id, "deepseek-v3.2")
	if !explicit {
		return nil
	}
	control := &wireCacheControl{Type: "ephemeral"}
	if retention == "long" && (strings.HasPrefix(id, "anthropic/") || strings.HasPrefix(id, "~anthropic/")) {
		control.TTL = "1h"
	}
	return control
}

func makeRequest(req model.Request) wireRequest {
	return makeRequestFor(req, false)
}

func makeRequestFor(req model.Request, goMode bool) wireRequest {
	messages := make([]wireMessage, 0, len(req.Messages)+1)
	if req.SystemPrompt != "" {
		messages = append(messages, wireMessage{Role: "system", Content: req.SystemPrompt})
	}
	var images []any
	flushImages := func() {
		if len(images) > 0 {
			messages = append(messages, wireMessage{Role: "user", Content: images})
			images = nil
		}
	}
	appendToolResult := func(block model.Block) {
		messages = append(messages, wireMessage{Role: "tool", Content: block.Text, ToolCallID: block.ToolUseID})
		if image := block.Image; image != nil {
			images = append(images,
				map[string]any{"type": "text", "text": "Image from tool call " + block.ToolUseID + ": " + block.Text},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": image.DataURL()}},
			)
		}
	}
	for _, message := range req.Messages {
		if message.Role == "assistant" {
			out := wireMessage{Role: "assistant"}
			hasOutput := false
			for _, block := range message.Content {
				switch block.Type {
				case "text":
					hasOutput = true
					text, _ := out.Content.(string)
					out.Content = text + block.Text
				case "thinking":
					if goMode && block.Signature == goReasoningSignature(req.Model) {
						out.ReasoningContent += block.Text
					}
				case "tool_use", "function_call":
					hasOutput = true
					arguments := string(block.Arguments)
					if arguments == "" {
						arguments = "{}"
					}
					out.ToolCalls = append(out.ToolCalls, wireToolCall{
						ID: block.ID, Type: "function",
						Function: wireCallFunction{Name: block.Name, Arguments: arguments},
					})
				case "tool_result", "function_call_output":
					// Tool outputs cannot be represented inside an assistant message.
					if hasOutput {
						flushImages()
						messages = appendAssistant(messages, out)
						out = wireMessage{Role: "assistant"}
						hasOutput = false
					}
					appendToolResult(block)
				}
			}
			if hasOutput || len(message.Content) == 0 {
				flushImages()
				messages = appendAssistant(messages, out)
			}
			continue
		}

		// Tool results are their own role=tool messages. Flush text around them so
		// the order of mixed generic blocks is retained.
		var text strings.Builder
		hasText := false
		flushText := func() {
			if !hasText {
				return
			}
			flushImages()
			messages = append(messages, wireMessage{Role: message.Role, Content: text.String()})
			text.Reset()
			hasText = false
		}
		for _, block := range message.Content {
			switch block.Type {
			case "text":
				hasText = true
				text.WriteString(block.Text)
			case "tool_result", "function_call_output":
				flushText()
				appendToolResult(block)
			}
		}
		flushText()
		if len(message.Content) == 0 {
			flushImages()
			messages = append(messages, wireMessage{Role: message.Role})
		}
	}
	flushImages()

	tools := make([]wireTool, 0, len(req.Tools))
	for _, tool := range req.Tools {
		tools = append(tools, wireTool{Type: "function", Function: wireToolFunction{
			Name: tool.Name, Description: tool.Description, Parameters: tool.InputSchema,
		}})
	}
	if goMode {
		return wireRequest{Model: req.Model, Messages: messages, Tools: tools,
			MaxTokens: req.MaxTokens, Stream: true, StreamOptions: streamOptions{IncludeUsage: true}}
	}
	cacheControl := openRouterExplicitCache(req.Model, req.CacheRetention)
	if cacheControl != nil {
		if len(messages) != 0 && messages[0].Role == "system" {
			text, _ := messages[0].Content.(string)
			messages[0].Content = []wireTextBlock{{Type: "text", Text: text, CacheControl: cacheControl}}
		}
		if len(tools) != 0 && (strings.HasPrefix(strings.ToLower(req.Model), "anthropic/") || strings.HasPrefix(strings.ToLower(req.Model), "~anthropic/")) {
			tools[len(tools)-1].CacheControl = cacheControl
		}
		if len(messages) != 0 {
			last := &messages[len(messages)-1]
			if last.Role == "user" || last.Role == "tool" {
				if text, ok := last.Content.(string); ok {
					last.Content = []wireTextBlock{{Type: "text", Text: text, CacheControl: cacheControl}}
				}
			}
		}
	}
	sessionID, promptCacheKey, promptCacheRetention := "", "", ""
	var promptCacheOptions *wirePromptCacheOptions
	if req.CacheRetention == "short" || req.CacheRetention == "long" {
		sessionID = req.CacheKey
	}
	if strings.HasPrefix(strings.ToLower(req.Model), "openai/") {
		if req.CacheRetention == "short" || req.CacheRetention == "long" {
			promptCacheKey = req.CacheKey
			if len([]rune(promptCacheKey)) > 64 {
				promptCacheKey = string([]rune(promptCacheKey)[:64])
			}
		}
		if req.CacheRetention == "long" && strings.HasPrefix(strings.ToLower(req.Model), "openai/gpt-5") {
			promptCacheRetention = "24h"
		}
		if req.CacheRetention == "none" && strings.Contains(strings.ToLower(req.Model), "gpt-5.6") {
			promptCacheOptions = &wirePromptCacheOptions{Mode: "explicit"}
		}
	}
	return wireRequest{
		Model: req.Model, Messages: messages, Tools: tools, MaxTokens: req.MaxTokens,
		Reasoning: reasoningForLevel(req.ReasoningLevel), Stream: true, StreamOptions: streamOptions{IncludeUsage: true},
		SessionID: sessionID, PromptCacheKey: promptCacheKey,
		PromptCacheRetention: promptCacheRetention, PromptCacheOptions: promptCacheOptions,
	}
}

func appendAssistant(messages []wireMessage, message wireMessage) []wireMessage {
	if len(message.ToolCalls) == 0 {
		message.ReasoningContent = ""
	}
	return append(messages, message)
}

type streamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type streamEnvelope struct {
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Content          string           `json:"content"`
			Reasoning        string           `json:"reasoning"`
			ReasoningContent string           `json:"reasoning_content"`
			ToolCalls        []streamToolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens        int      `json:"prompt_tokens"`
		CompletionTokens    int      `json:"completion_tokens"`
		Cost                *float64 `json:"cost"`
		PromptTokensDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
	Error *wireError `json:"error"`
}

type wireError struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Type    string          `json:"type"`
}

type accumulatedCall struct {
	id        strings.Builder
	name      strings.Builder
	arguments strings.Builder
}

func (p *provider) ListModels(ctx context.Context) ([]model.ModelInfo, error) {
	if p.goCatalogURL != "" {
		return p.listGoModels(ctx)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+"/models", nil)
	if err != nil {
		return nil, fmt.Errorf("openrouter: create model-list request: %w", err)
	}
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if p.appName != "" {
		httpReq.Header.Set("X-Title", p.appName)
	}
	if p.referer != "" {
		httpReq.Header.Set("HTTP-Referer", p.referer)
	}
	httpResp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openrouter: list models: %w", err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return nil, httpStatusError(p.name(), httpResp)
	}
	var envelope struct {
		Data []struct {
			ID                  string   `json:"id"`
			Name                string   `json:"name"`
			ContextLength       int      `json:"context_length"`
			SupportedParameters []string `json:"supported_parameters"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(httpResp.Body, 32<<20)).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("openrouter: decode model list: %w", err)
	}
	models := make([]model.ModelInfo, 0, len(envelope.Data))
	for _, item := range envelope.Data {
		if strings.TrimSpace(item.ID) == "" {
			continue
		}
		reasoning := false
		for _, parameter := range item.SupportedParameters {
			if parameter == "reasoning" || parameter == "include_reasoning" {
				reasoning = true
				break
			}
		}
		models = append(models, model.ModelInfo{ID: item.ID, Name: item.Name, ContextWindow: item.ContextLength, Reasoning: reasoning})
	}
	return models, nil
}

func (p *provider) Stream(ctx context.Context, req model.Request, onEvent func(model.StreamEvent)) (model.Response, error) {
	goMode := p.goCatalogURL != ""
	if goMode {
		if !secureGoEndpoint(p.baseURL) {
			return model.Response{}, errors.New("opencode-go: inference requires HTTPS or a loopback IP")
		}
		if strings.TrimSpace(req.CacheKey) == "" {
			return model.Response{}, errors.New("opencode-go: a conversation session ID is required")
		}
	}
	if !validReasoningLevel(req.ReasoningLevel) {
		return model.Response{}, fmt.Errorf("%s: invalid reasoning level %q", p.name(), req.ReasoningLevel)
	}
	var cleaned, repaired int
	req.Messages, cleaned, repaired = model.CleanAndRepairMessages(req.Messages, model.ToolCallInputErrorMessage)
	if cleaned != 0 || repaired != 0 {
		log.Printf("warning: %s: cleaned %d invalid tool-call argument value and repaired %d missing result before encoding request", p.name(), cleaned, repaired)
	}
	body, err := json.Marshal(makeRequestFor(req, goMode))
	if err != nil {
		return model.Response{}, fmt.Errorf("%s: encode request: %w", p.name(), err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return model.Response{}, fmt.Errorf("%s: create request: %w", p.name(), err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if goMode {
		httpReq.Header.Set("User-Agent", p.userAgent)
		httpReq.Header.Set("X-OpenCode-Session", req.CacheKey)
	}
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if p.appName != "" {
		httpReq.Header.Set("X-Title", p.appName)
	}
	if p.referer != "" {
		httpReq.Header.Set("HTTP-Referer", p.referer)
	}

	httpResp, err := p.httpClient.Do(httpReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return model.Response{}, ctxErr
		}
		return model.Response{}, fmt.Errorf("%s: send request: %w", p.name(), err)
	}
	defer httpResp.Body.Close()
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		return model.Response{}, httpStatusError(p.name(), httpResp)
	}

	var result model.Response
	var thinking, text strings.Builder
	var nativeReasoning bool
	calls := make(map[int]*accumulatedCall)
	err = readSSE(p.name(), httpResp.Body, func(event, data string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if data == "[DONE]" {
			return true, nil
		}
		var envelope streamEnvelope
		if err := json.Unmarshal([]byte(data), &envelope); err != nil {
			return false, fmt.Errorf("%s: decode SSE event %q: %w", p.name(), event, err)
		}
		if envelope.Error != nil {
			return false, apiError(p.name(), envelope.Error)
		}
		if envelope.Usage.PromptTokens != 0 {
			result.InputTokens = envelope.Usage.PromptTokens
		}
		if envelope.Usage.CompletionTokens != 0 {
			result.OutputTokens = envelope.Usage.CompletionTokens
		}
		if envelope.Usage.PromptTokensDetails.CachedTokens != 0 {
			result.CacheReadTokens = envelope.Usage.PromptTokensDetails.CachedTokens
			result.InputTokens = envelope.Usage.PromptTokens - result.CacheReadTokens
			if result.InputTokens < 0 {
				result.InputTokens = 0
			}
		}
		if envelope.Usage.PromptTokensDetails.CacheWriteTokens != 0 {
			result.CacheWriteTokens = envelope.Usage.PromptTokensDetails.CacheWriteTokens
			result.InputTokens = envelope.Usage.PromptTokens - result.CacheReadTokens - result.CacheWriteTokens
			if result.InputTokens < 0 {
				result.InputTokens = 0
			}
		}
		if envelope.Usage.CompletionTokensDetails.ReasoningTokens != 0 {
			result.ReasoningTokens = envelope.Usage.CompletionTokensDetails.ReasoningTokens
		}
		if !goMode && envelope.Usage.Cost != nil {
			cost := *envelope.Usage.Cost
			result.CostUSD = &cost
		}
		for _, choice := range envelope.Choices {
			// Chat Completions defaults to one choice. Ignore any unsolicited
			// alternatives rather than combining independent answers.
			if choice.Index != 0 {
				continue
			}
			reasoning := choice.Delta.Reasoning
			if reasoning == "" || goMode && choice.Delta.ReasoningContent != "" {
				reasoning = choice.Delta.ReasoningContent
				nativeReasoning = nativeReasoning || reasoning != ""
			}
			if reasoning != "" {
				thinking.WriteString(reasoning)
				if onEvent != nil {
					onEvent(model.StreamEvent{Type: "thinking_delta", Text: reasoning})
				}
			}
			if choice.Delta.Content != "" {
				text.WriteString(choice.Delta.Content)
				if onEvent != nil {
					onEvent(model.StreamEvent{Type: "text_delta", Text: choice.Delta.Content})
				}
			}
			for _, delta := range choice.Delta.ToolCalls {
				call := calls[delta.Index]
				if call == nil {
					call = &accumulatedCall{}
					calls[delta.Index] = call
				}
				call.id.WriteString(delta.ID)
				call.name.WriteString(delta.Function.Name)
				call.arguments.WriteString(delta.Function.Arguments)
				if delta.Function.Arguments != "" && onEvent != nil {
					onEvent(model.StreamEvent{Type: "input_json_delta", Text: delta.Function.Arguments})
				}
			}
			if choice.FinishReason != nil {
				result.StopReason = mapFinishReason(*choice.FinishReason)
			}
		}
		return false, nil
	})
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return model.Response{}, ctxErr
		}
		return model.Response{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return model.Response{}, ctxErr
	}

	if goMode {
		if len(calls) != 0 && result.StopReason != "tool_use" && result.StopReason != "max_tokens" {
			return model.Response{}, fmt.Errorf("opencode-go: unexpected finish reason %q for tool calls", result.StopReason)
		}
		if len(calls) == 0 && result.StopReason == "tool_use" {
			return model.Response{}, errors.New("opencode-go: tool turn returned no calls")
		}
		for _, call := range calls {
			if strings.TrimSpace(call.id.String()) == "" || strings.TrimSpace(call.name.String()) == "" {
				return model.Response{}, errors.New("opencode-go: tool call is missing an ID or name")
			}
		}
	}
	if thinking.Len() != 0 {
		block := model.Block{Type: "thinking", Text: thinking.String()}
		if goMode && nativeReasoning {
			block.Signature = goReasoningSignature(req.Model)
		}
		result.Content = append(result.Content, block)
	}
	if text.Len() != 0 {
		result.Content = append(result.Content, model.Block{Type: "text", Text: text.String()})
	}
	indices := make([]int, 0, len(calls))
	for index := range calls {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	for _, index := range indices {
		call := calls[index]
		arguments := call.arguments.String()
		if arguments == "" {
			arguments = "{}"
		}
		result.Content = append(result.Content, model.Block{
			Type: "tool_use", ID: call.id.String(), Name: call.name.String(),
			Arguments: json.RawMessage(arguments),
		})
	}
	if result.StopReason == "" && len(calls) != 0 {
		result.StopReason = "tool_use"
	}
	model.NormalizeToolCallArguments(result.Content)
	return result, nil
}

func mapFinishReason(reason string) string {
	switch reason {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	default:
		return reason
	}
}

func readSSE(providerName string, r io.Reader, handle func(event, data string) (bool, error)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 32*1024), 16*1024*1024)
	var event string
	var data []string
	dispatch := func() (bool, error) {
		if len(data) == 0 {
			event = ""
			return false, nil
		}
		stop, err := handle(event, strings.Join(data, "\n"))
		event, data = "", nil
		return stop, err
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			stop, err := dispatch()
			if err != nil || stop {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			field, value = line, ""
		} else if strings.HasPrefix(value, " ") {
			value = value[1:]
		}
		switch field {
		case "event":
			event = value
		case "data":
			data = append(data, value)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%s: read SSE stream: %w", providerName, err)
	}
	stop, err := dispatch()
	if err != nil {
		return err
	}
	if stop {
		return nil
	}
	return fmt.Errorf("%s: SSE stream ended before [DONE]", providerName)
}

func httpStatusError(providerName string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	message := strings.TrimSpace(string(body))
	var envelope struct {
		Error *wireError `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Error != nil && envelope.Error.Message != "" {
		message = formatAPIError(envelope.Error)
	}
	if message == "" {
		message = http.StatusText(response.StatusCode)
	}
	code := ""
	if envelope.Error != nil {
		code = strings.Trim(strings.TrimSpace(string(envelope.Error.Code)), `"`)
		if code == "" || code == "null" {
			code = envelope.Error.Type
		}
	}
	return &model.ProviderError{
		Message:    fmt.Sprintf("%s: HTTP %s: %s", providerName, response.Status, message),
		StatusCode: response.StatusCode, Code: code,
		RetryAfter: model.ParseRetryAfter(response.Header.Get("Retry-After"), time.Now()),
	}
}

func apiError(providerName string, err *wireError) error {
	message := formatAPIError(err)
	if message == "" {
		message = "streaming API error"
	}
	code := ""
	if err != nil {
		code = strings.Trim(strings.TrimSpace(string(err.Code)), `"`)
		if code == "" || code == "null" {
			code = err.Type
		}
	}
	return &model.ProviderError{Message: providerName + ": " + message, Code: code}
}

func formatAPIError(err *wireError) string {
	if err == nil {
		return ""
	}
	kind := strings.TrimSpace(err.Type)
	if code := strings.Trim(strings.TrimSpace(string(err.Code)), `"`); code != "" && code != "null" {
		kind = code
	}
	if kind != "" && err.Message != "" {
		return kind + ": " + err.Message
	}
	if err.Message != "" {
		return err.Message
	}
	return kind
}
