// Package agent implements Notch's small provider-independent agent loop.
package agent

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trobrock/notch/internal/delegation"
	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/pricing"
	"github.com/trobrock/notch/internal/session"
)

var (
	ErrNotProcessing         = errors.New("agent is not processing")
	ErrMaxTurns              = errors.New("maximum turns reached")
	ErrMaxCost               = errors.New("maximum cost reached")
	ErrMaxTokenContinuations = errors.New("model repeatedly reached the maximum output token limit")
	ErrPricingUnknown        = errors.New("model price is unknown; cannot enforce maximum cost")
	ErrIdleTimeout           = errors.New("agent idle timeout reached")
)

const (
	toolExecutionEndCleanupTimeout   = 5 * time.Second
	claudeBashPrompt                 = "Do not prefix a bash command with 'cd ...;' or 'cd ... &&' when the tool is already in the right working directory. Run the command directly. When a different directory is needed, set the bash tool's 'cwd' instead. For file inspection, prefer the dedicated read, grep, find, and ls tools. Use bash when those tools cannot express the operation."
	invalidToolCallInputMessage      = model.ToolCallInputErrorMessage
	maxTokensContinuationMessage     = "Continue from where you left off. Do not repeat completed work."
	maxConsecutiveTokenContinuations = 2
	defaultMaxTokens                 = 16384
)

func systemPromptForModel(base, providerName, modelName string) string {
	providerName = strings.ToLower(strings.TrimSpace(providerName))
	modelName = strings.ToLower(strings.TrimSpace(modelName))
	if providerName != "anthropic" && providerName != "anthropic-claude-code" && providerName != "claude-agent" && !strings.Contains(modelName, "claude") {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return claudeBashPrompt
	}
	return base + "\n\n" + claudeBashPrompt
}

type QueuedMessage struct {
	ID   string `json:"id"`
	Mode string `json:"mode"`
	Text string `json:"text"`
}

type Event struct {
	CompactionReason string                `json:"compaction_reason,omitempty"`
	DurationMS       int64                 `json:"duration_ms,omitempty"`
	Type             string                `json:"type"`
	Text             string                `json:"text,omitempty"`
	ToolName         string                `json:"tool_name,omitempty"`
	ToolCallID       string                `json:"tool_call_id,omitempty"`
	ToolUpdateMode   string                `json:"tool_update_mode,omitempty"`
	Arguments        json.RawMessage       `json:"arguments,omitempty"`
	Result           *extension.ToolResult `json:"result,omitempty"`
	Usage            *Usage                `json:"usage,omitempty"`
	ContextUsage     *ContextUsage         `json:"context_usage,omitempty"`
	Auto             bool                  `json:"auto,omitempty"`
	Aborted          bool                  `json:"aborted,omitempty"`
	Canceled         bool                  `json:"canceled,omitempty"`
	WillRetry        bool                  `json:"will_retry,omitempty"`
	Queue            []QueuedMessage       `json:"queue,omitempty"`
	Queued           *QueuedMessage        `json:"queued,omitempty"`
	Message          *model.Message        `json:"message,omitempty"`
	StopReason       string                `json:"stop_reason,omitempty"`
	DelegationUsage  *delegation.Usage     `json:"delegation_usage,omitempty"`
	Attempt          int                   `json:"attempt,omitempty"`
	MaxAttempts      int                   `json:"max_attempts,omitempty"`
	DelayMS          int64                 `json:"delay_ms,omitempty"`
	*SessionInfo
	NumTurns       int      `json:"num_turns"`
	WallMS         int64    `json:"wall_ms"`
	FinalAssistant string   `json:"final_assistant_text"`
	TotalCostUSD   *float64 `json:"total_cost_usd,omitempty"`
	CostKnown      *bool    `json:"cost_known,omitempty"`
	CostSource     string   `json:"cost_source,omitempty"`
	PricingVersion string   `json:"pricing_version,omitempty"`
	PricingError   string   `json:"pricing_error,omitempty"`
}

type SessionInfo struct {
	NotchVersion           string   `json:"notch_version"`
	Provider               string   `json:"provider"`
	Model                  string   `json:"model"`
	ThinkingLevel          string   `json:"thinking_level"`
	EffectiveThinkingLevel string   `json:"effective_thinking_level"`
	Tools                  []string `json:"tools"`
	CWD                    string   `json:"cwd"`
	WorkspaceTrusted       bool     `json:"workspace_trusted"`
	InstructionFiles       []string `json:"instruction_files"`
	Skills                 []string `json:"skills"`
}

type Usage struct {
	InputTokens      int      `json:"input_tokens"`
	OutputTokens     int      `json:"output_tokens"`
	CacheReadTokens  int      `json:"cache_read_tokens"`
	CacheWriteTokens int      `json:"cache_write_tokens"`
	ReasoningTokens  int      `json:"reasoning_tokens"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	ProviderCostUSD  *float64 `json:"provider_cost_usd,omitempty"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd,omitempty"`
	CostSource       string   `json:"cost_source,omitempty"`
	PricingVersion   string   `json:"pricing_version,omitempty"`
	CostKnown        *bool    `json:"cost_known,omitempty"`
	PricingError     string   `json:"pricing_error,omitempty"`
}

type CompactionConfig struct {
	Enabled          bool
	ContextWindow    int
	ReserveTokens    int
	KeepRecentTokens int
}

type RetryConfig struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

type Config struct {
	Pricing          *pricing.Service
	Provider         model.Provider
	ProviderName     string
	Registry         *extension.Registry
	Session          *session.Session
	Model            string
	ExploreModel     string
	SystemPrompt     string
	MaxTokens        int
	ThinkingLevel    string
	CacheRetention   string
	Compaction       CompactionConfig
	Retry            RetryConfig
	MaxTurns         int
	MaxCostUSD       float64
	SessionInfo      SessionInfo
	IdleTimeout      time.Duration
	OnThinkingChange func(string)
}

type providerSwitch struct {
	providerName  string
	provider      model.Provider
	model         string
	contextWindow int
}

type Agent struct {
	pricing          *pricing.Service
	provider         model.Provider
	providerName     string
	registry         *extension.Registry
	session          *session.Session
	model            string
	exploreModel     string
	system           string
	maxTokens        int
	cacheRetention   string
	cacheKey         string
	compaction       CompactionConfig
	retry            RetryConfig
	maxTurns         int
	maxCostUSD       float64
	sessionInfo      SessionInfo
	idleTimeout      time.Duration
	onThinkingChange func(string)

	// mu serializes operations which mutate conversation or session state.
	mu                  sync.Mutex
	messages            []model.Message
	reportedInputTokens int
	reportedEstimate    int
	messageCount        atomic.Int64

	// settingsMu is deliberately independent of mu: UI settings such as the
	// thinking level remain responsive while Prompt is waiting on a provider.
	settingsMu    sync.RWMutex
	thinkingLevel string

	queueMu       sync.Mutex
	processing    bool
	queueSequence uint64
	steering      []QueuedMessage
	followUps     []QueuedMessage
	queueEmit     func(Event)
	pendingSwitch *providerSwitch
}

func validCacheRetention(value string) bool {
	switch value {
	case "none", "short", "long":
		return true
	default:
		return false
	}
}

func newCacheKey(store *session.Session) (string, error) {
	if store != nil && store.Header.ID != "" {
		return "notch-" + store.Header.ID, nil
	}
	var value [16]byte
	if _, err := crand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate prompt cache key: %w", err)
	}
	return "notch-" + hex.EncodeToString(value[:]), nil
}

func New(cfg Config) (*Agent, error) {
	if cfg.Pricing == nil {
		cfg.Pricing = pricing.NewService("", 0, true)
	}
	if cfg.Provider == nil {
		return nil, errors.New("agent requires a provider")
	}
	if cfg.Registry == nil {
		return nil, errors.New("agent requires an extension registry")
	}
	if cfg.Model == "" {
		return nil, errors.New("agent requires a model")
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = defaultMaxTokens
	}
	if cfg.ThinkingLevel == "" {
		cfg.ThinkingLevel = "off"
	}
	if !validThinkingLevel(cfg.ThinkingLevel) {
		return nil, fmt.Errorf("invalid thinking level %q", cfg.ThinkingLevel)
	}
	if cfg.CacheRetention == "" {
		cfg.CacheRetention = "short"
	}
	cfg.CacheRetention = strings.ToLower(strings.TrimSpace(cfg.CacheRetention))
	if !validCacheRetention(cfg.CacheRetention) {
		return nil, fmt.Errorf("invalid cache retention %q", cfg.CacheRetention)
	}
	cacheKey, err := newCacheKey(cfg.Session)
	if err != nil {
		return nil, err
	}
	cfg.Compaction = defaultCompactionConfig(cfg.Compaction)
	if cfg.Retry.MaxAttempts <= 0 {
		cfg.Retry.MaxAttempts = 3
	}
	if cfg.Retry.BaseDelay <= 0 {
		cfg.Retry.BaseDelay = time.Second
	}
	if cfg.Retry.MaxDelay <= 0 {
		cfg.Retry.MaxDelay = 30 * time.Second
	}
	if cfg.Retry.MaxDelay < cfg.Retry.BaseDelay {
		cfg.Retry.MaxDelay = cfg.Retry.BaseDelay
	}
	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" && cfg.Session != nil {
		providerName = cfg.Session.Header.Provider
	}
	a := &Agent{
		pricing:  cfg.Pricing,
		provider: cfg.Provider, providerName: providerName, registry: cfg.Registry, session: cfg.Session,
		model: cfg.Model, exploreModel: strings.TrimSpace(cfg.ExploreModel), system: cfg.SystemPrompt, maxTokens: cfg.MaxTokens,
		thinkingLevel: cfg.ThinkingLevel, cacheRetention: cfg.CacheRetention, cacheKey: cacheKey,
		compaction: cfg.Compaction, retry: cfg.Retry, maxTurns: cfg.MaxTurns, maxCostUSD: cfg.MaxCostUSD,
		sessionInfo: cfg.SessionInfo, idleTimeout: cfg.IdleTimeout, onThinkingChange: cfg.OnThinkingChange,
	}
	if cfg.Session != nil {
		a.messages = cloneMessages(cfg.Session.Messages)
	}
	a.messageCount.Store(int64(len(a.messages)))
	return a, nil
}

func (a *Agent) Messages() []model.Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return cloneMessages(a.messages)
}

// MessageCount returns the current effective context size without waiting for
// an active provider request or tool execution.
func (a *Agent) MessageCount() int { return int(a.messageCount.Load()) }

// QueueStatus returns whether a prompt is active and snapshots pending queues.
func (a *Agent) QueueStatus() (processing bool, steering, followUps []QueuedMessage) {
	a.queueMu.Lock()
	defer a.queueMu.Unlock()
	return a.processing, append([]QueuedMessage(nil), a.steering...), append([]QueuedMessage(nil), a.followUps...)
}

func (a *Agent) appendMessage(message model.Message) error {
	cleaned, invalid := model.CleanMessages([]model.Message{message})
	message = cleaned[0]
	if invalid != 0 {
		log.Printf("warning: cleaned %d invalid tool-call argument value before saving conversation history", invalid)
	}
	if a.session != nil {
		if err := a.session.AppendMessage(message); err != nil {
			return err
		}
	}
	a.messages = append(a.messages, message)
	a.messageCount.Store(int64(len(a.messages)))
	return nil
}

func (a *Agent) responseUsage(response model.Response, cacheRetention, providerName, modelName string) Usage {
	usage := Usage{
		InputTokens: response.InputTokens, OutputTokens: response.OutputTokens,
		CacheReadTokens: response.CacheReadTokens, CacheWriteTokens: response.CacheWriteTokens,
		ReasoningTokens: response.ReasoningTokens,
	}
	if response.CostUSD != nil {
		providerCost := *response.CostUSD
		usage.ProviderCostUSD = &providerCost
		usage.CostUSD = &providerCost
		usage.CostSource = "provider"
	}
	estimator := a.pricing
	if estimator == nil {
		estimator = pricing.NewService("", 0, true)
	}
	if estimated, version, ok := estimator.Estimate(providerName, modelName, cacheRetention, response); response.APIPricingEligible && ok {
		usage.EstimatedCostUSD = &estimated
		usage.PricingVersion = version
		if usage.CostUSD == nil {
			usage.CostUSD = &estimated
			usage.CostSource = "api_list_price_estimate"
		}
	}
	known := usage.CostUSD != nil
	usage.CostKnown = &known
	if !known {
		usage.PricingError = "price_unknown"
	}
	return usage
}

func (a *Agent) appendUsage(response model.Response, delegated delegation.Usage, cacheRetention, providerName, modelName string) error {
	if a.session == nil {
		return nil
	}
	usage := a.responseUsage(response, cacheRetention, providerName, modelName)
	entry := session.TokenUsage{
		InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
		CacheReadTokens: usage.CacheReadTokens, CacheWriteTokens: usage.CacheWriteTokens,
		ReasoningTokens: usage.ReasoningTokens, CostUSD: usage.CostUSD,
		ProviderCostUSD: usage.ProviderCostUSD, EstimatedCostUSD: usage.EstimatedCostUSD,
		CostSource: usage.CostSource, PricingVersion: usage.PricingVersion,
	}
	if delegated.Empty() {
		return a.session.AppendUsage(providerName, modelName, entry, response.StopReason)
	}
	return a.session.AppendUsage(providerName, modelName, entry, response.StopReason, session.DelegatedUsage{
		Turns: delegated.Turns, InputTokens: delegated.InputTokens, OutputTokens: delegated.OutputTokens,
		CacheReadTokens: delegated.CacheReadTokens, CacheWriteTokens: delegated.CacheWriteTokens,
		ReasoningTokens: delegated.ReasoningTokens, CostUSD: delegated.CostUSD,
		WallMS: delegated.WallMS, Calls: delegated.Calls,
	})
}

// Prompt runs until the model produces a final response without tool calls.
// Steer queues a user message for the next model turn after the current turn
// and any tool results complete.
func (a *Agent) Steer(text string) (QueuedMessage, error) { return a.enqueueMessage("steer", text) }

// FollowUp queues a user message for after the current agent run would
// otherwise settle.
func (a *Agent) FollowUp(text string) (QueuedMessage, error) {
	return a.enqueueMessage("follow_up", text)
}

func (a *Agent) enqueueMessage(mode, text string) (QueuedMessage, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return QueuedMessage{}, errors.New("queued message is empty")
	}
	a.queueMu.Lock()
	if !a.processing {
		a.queueMu.Unlock()
		return QueuedMessage{}, ErrNotProcessing
	}
	a.queueSequence++
	message := QueuedMessage{ID: fmt.Sprintf("q-%d", a.queueSequence), Mode: mode, Text: text}
	if mode == "follow_up" {
		a.followUps = append(a.followUps, message)
	} else {
		a.steering = append(a.steering, message)
	}
	emit, queue := a.queueEmit, a.queueSnapshotLocked()
	a.queueMu.Unlock()
	if emit != nil {
		emit(Event{Type: "queue_update", Queue: queue})
	}
	return message, nil
}

func (a *Agent) beginProcessing(emit func(Event)) {
	a.queueMu.Lock()
	a.processing, a.queueEmit = true, emit
	queue := a.queueSnapshotLocked()
	a.queueMu.Unlock()
	if len(queue) != 0 {
		emit(Event{Type: "queue_update", Queue: queue})
	}
}

func (a *Agent) endProcessing() {
	a.queueMu.Lock()
	a.processing, a.queueEmit = false, nil
	a.queueMu.Unlock()
}

func (a *Agent) queueSnapshotLocked() []QueuedMessage {
	queue := make([]QueuedMessage, 0, len(a.steering)+len(a.followUps))
	queue = append(queue, a.steering...)
	queue = append(queue, a.followUps...)
	return queue
}

func (a *Agent) takeQueued(mode string) (QueuedMessage, bool) {
	a.queueMu.Lock()
	var message QueuedMessage
	var ok bool
	if mode == "steer" && len(a.steering) != 0 {
		message, a.steering, ok = a.steering[0], a.steering[1:], true
	} else if mode == "follow_up" && len(a.followUps) != 0 {
		message, a.followUps, ok = a.followUps[0], a.followUps[1:], true
	}
	emit, queue := a.queueEmit, a.queueSnapshotLocked()
	a.queueMu.Unlock()
	if ok && emit != nil {
		copy := message
		emit(Event{Type: "queue_delivered", Queued: &copy})
		emit(Event{Type: "queue_update", Queue: queue})
	}
	return message, ok
}

func (a *Agent) settleOrTakeQueued() (QueuedMessage, bool) {
	message, _, ok := a.settleOrTakeQueuedOr("")
	return message, ok
}

// settleOrTakeQueuedOr atomically gives queued human input priority over an
// automatic fallback. It keeps queueing open when the fallback is selected.
func (a *Agent) settleOrTakeQueuedOr(fallback string) (QueuedMessage, bool, bool) {
	a.queueMu.Lock()
	var message QueuedMessage
	var queued, ok bool
	if len(a.steering) != 0 {
		message, a.steering, queued, ok = a.steering[0], a.steering[1:], true, true
	} else if len(a.followUps) != 0 {
		message, a.followUps, queued, ok = a.followUps[0], a.followUps[1:], true, true
	} else if fallback != "" {
		message, ok = QueuedMessage{Mode: "automatic", Text: fallback}, true
	} else {
		a.processing, a.queueEmit = false, nil
	}
	emit, queue := a.queueEmit, a.queueSnapshotLocked()
	a.queueMu.Unlock()
	if queued && emit != nil {
		copy := message
		emit(Event{Type: "queue_delivered", Queued: &copy})
		emit(Event{Type: "queue_update", Queue: queue})
	}
	return message, queued, ok
}

type idleActivityKey struct{}

func touchIdleActivity(ctx context.Context) {
	if touch, ok := ctx.Value(idleActivityKey{}).(func()); ok {
		touch()
	}
}

// Calls are serialized so an Agent's history and session remain ordered.
func (a *Agent) Prompt(ctx context.Context, text string, emit func(Event)) error {
	return a.PromptWithStart(ctx, text, emit, nil)
}

// PromptWithStart is Prompt with a callback invoked after queueing becomes
// available but before model work starts. RPC uses it to acknowledge a prompt
// before any streamed events can be emitted.
func (a *Agent) PromptWithStart(ctx context.Context, text string, emit func(Event), started func()) error {
	if a.idleTimeout <= 0 {
		return a.promptWithStart(ctx, text, emit, started)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var timerMu sync.Mutex
	timer := time.AfterFunc(a.idleTimeout, func() { cancel(ErrIdleTimeout) })
	defer timer.Stop()
	touch := func() { timerMu.Lock(); timer.Reset(a.idleTimeout); timerMu.Unlock() }
	runCtx = context.WithValue(runCtx, idleActivityKey{}, touch)
	if emit == nil {
		emit = func(Event) {}
	}
	activity := func(event Event) {
		switch event.Type {
		case "turn_start", "text_delta", "thinking_delta", "turn_end", "tool_start", "tool_update", "tool_end", "provider_retry", "delegation_usage":
			touch()
		}
		emit(event)
	}
	err := a.promptWithStart(runCtx, text, activity, started)
	if errors.Is(err, context.Canceled) && errors.Is(context.Cause(runCtx), ErrIdleTimeout) {
		return ErrIdleTimeout
	}
	return err
}

func (a *Agent) promptWithStart(ctx context.Context, text string, emit func(Event), started func()) (runErr error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if emit == nil {
		emit = func(Event) {}
	}
	a.beginProcessing(emit)
	defer a.endProcessing()
	if aborter, ok := a.provider.(model.PendingTurnAborter); ok {
		defer aborter.AbortPendingTurn()
	}
	if started != nil {
		started()
	}

	startedAt := time.Now()
	totals := Usage{}
	turns := 0
	maxTokenContinuations := 0
	costKnown := true
	finalText := ""
	stop := "end_turn"
	sessionInfo := a.sessionInfo
	sessionInfo.Provider, sessionInfo.Model = a.providerName, a.model
	sessionInfo.ThinkingLevel, sessionInfo.EffectiveThinkingLevel = a.ThinkingLevels()
	sessionInfo.Tools = sessionInfo.Tools[:0]
	for _, tool := range a.registry.Definitions() {
		sessionInfo.Tools = append(sessionInfo.Tools, tool.Name)
	}
	emit(Event{Type: "session_start", SessionInfo: &sessionInfo})
	defer func() {
		switch {
		case errors.Is(runErr, ErrMaxTurns):
			stop = "max_turns"
		case errors.Is(runErr, ErrMaxCost):
			stop = "max_cost"
		case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded):
			if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) && !errors.Is(cause, context.DeadlineExceeded) {
				stop = "error"
			} else {
				stop = "canceled"
			}
		case runErr != nil:
			stop = "error"
		}
		var totalCost *float64
		if costKnown {
			value := 0.0
			if totals.CostUSD != nil {
				value = *totals.CostUSD
			}
			totalCost = &value
		}
		known := costKnown
		e := Event{Type: "run_end", Usage: &totals, StopReason: stop, NumTurns: turns,
			WallMS: time.Since(startedAt).Milliseconds(), FinalAssistant: finalText,
			TotalCostUSD: totalCost, CostKnown: &known, CostSource: totals.CostSource,
			PricingVersion: totals.PricingVersion}
		if !costKnown {
			e.PricingError = "price_unknown"
		}
		hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, _ = a.registry.RunHooksBestEffort(hookCtx, "run_end", map[string]any{
			"stop_reason": stop, "num_turns": turns, "wall_ms": e.WallMS,
			"final_assistant_text": finalText, "total_cost_usd": totalCost,
			"cost_known": known, "pricing_error": e.PricingError,
		})
		cancel()
		emit(e)
	}()

	if err := ctx.Err(); err != nil {
		return err
	}
	if text != "" {
		if err := a.appendMessage(model.TextMessage("user", text)); err != nil {
			return err
		}
	}
	if queued, ok := a.takeQueued("steer"); ok {
		if err := a.appendMessage(model.TextMessage("user", queued.Text)); err != nil {
			return err
		}
	}

	checkBudget := func() error {
		if a.maxCostUSD > 0 {
			if !costKnown {
				return ErrPricingUnknown
			}
			if totals.CostUSD != nil && *totals.CostUSD >= a.maxCostUSD {
				return ErrMaxCost
			}
		}
		return nil
	}
	autoCompact := func(reason string) error {
		err := a.compactLocked(ctx, "", true, func(e Event) {
			if e.Type == "compaction_end" && e.Usage != nil {
				addUsage(&totals, *e.Usage)
				costKnown = costKnown && e.Usage.CostUSD != nil
			}
			emit(e)
		}, reason)
		if err != nil {
			return err
		}
		return checkBudget()
	}
	for turn := 0; ; turn++ {
		if a.maxTurns > 0 && turn >= a.maxTurns {
			return ErrMaxTurns
		}
		system := systemPromptForModel(a.system, a.providerName, a.model)
		before, err := a.registry.RunHooks(ctx, "before_agent_start", map[string]any{
			"system_prompt": system, "provider": a.providerName, "model": a.model,
			"thinking_level": a.ThinkingLevel(), "turn": turn,
		})
		if err != nil {
			return err
		}
		if value, ok := before["system_prompt"].(string); ok {
			system = value
		}
		if halt, _ := before["stop"].(bool); halt {
			if reason, _ := before["stop_reason"].(string); reason != "" {
				stop = reason
			} else {
				stop = "extension_stop"
			}
			return nil
		}

		if a.shouldAutoCompactLocked() {
			if compactErr := autoCompact("threshold"); compactErr != nil && !errors.Is(compactErr, ErrNothingToCompact) {
				return compactErr
			}
		}
		var requestEstimate int
		requestProvider, requestModel := a.providerName, a.model
		var response model.Response
		var requestMessages []model.Message
		var savedToolResults map[string]extension.SavedToolResult
		recovered := false
		for {
			requestMessages, savedToolResults = contextWithToolExcerpts(a.messages, a.canRecoverToolResults())
			contextEvent, contextErr := a.registry.RunHooks(ctx, "context", map[string]any{"messages": requestMessages, "turn": turn})
			if contextErr != nil {
				return contextErr
			}
			if replacement, ok := decodeHookMessages(contextEvent["messages"]); ok {
				requestMessages = replacement
			}
			var cleaned, repaired int
			requestMessages, cleaned, repaired = model.CleanAndRepairMessages(requestMessages, invalidToolCallInputMessage)
			if cleaned != 0 || repaired != 0 {
				log.Printf("warning: cleaned %d invalid tool-call argument value and repaired %d missing result before provider request", cleaned, repaired)
			}
			if !recovered {
				emit(Event{Type: "turn_start"})
				_, _ = a.registry.RunHooks(ctx, "agent_start", map[string]any{"model": a.model, "turn": turn})
			}
			definitions := a.registry.Definitions()
			requestEstimate = a.estimatedContextTokensWithDefinitionsLocked(definitions)
			request := model.Request{Model: requestModel, SystemPrompt: system, Messages: requestMessages,
				Tools: definitions, MaxTokens: a.maxTokens, ReasoningLevel: a.ThinkingLevel(),
				CacheRetention: a.cacheRetention, CacheKey: a.cacheKey}
			var overflow bool
			response, err, overflow = a.streamWithRetryMode(ctx, request, emit, true)
			if !overflow || recovered || !a.compaction.Enabled || ctx.Err() != nil {
				break
			}
			if compactErr := autoCompact("overflow"); compactErr != nil {
				if !errors.Is(compactErr, ErrNothingToCompact) {
					err = errors.Join(err, compactErr)
				}
				break
			}
			recovered = true
		}
		if err != nil {
			_, _ = a.registry.RunHooks(ctx, "agent_error", map[string]any{"message": err.Error(), "model": a.model, "turn": turn})
			emit(Event{Type: "error", Text: err.Error()})
			return err
		}
		turns++
		if response.StopReason == "max_tokens" {
			for i := range response.Content {
				if response.Content[i].Type == "tool_use" || response.Content[i].Type == "function_call" {
					response.Content[i].IsError = true
				}
			}
		}
		invalidToolCalls := 0
		for _, block := range response.Content {
			if (block.Type == "tool_use" || block.Type == "function_call") && block.IsError {
				invalidToolCalls++
			}
		}
		invalidToolCalls += model.NormalizeToolCallArguments(response.Content)
		if invalidToolCalls != 0 {
			warning := invalidToolCallInputMessage
			if response.StopReason == "max_tokens" {
				warning = "the model reached its token limit in the middle of a tool call; " + invalidToolCallInputMessage
			}
			log.Printf("warning: %s", warning)
			emit(Event{Type: "error", Text: warning})
		}
		if response.TotalInputTokens() > 0 {
			a.reportedInputTokens, a.reportedEstimate = response.TotalInputTokens(), requestEstimate
		} else {
			a.reportedInputTokens, a.reportedEstimate = 0, 0
		}
		assistant := model.Message{Role: "assistant", Content: response.Content}
		finalText = assistantText(assistant)
		turnUsage := a.responseUsage(response, a.cacheRetention, requestProvider, requestModel)
		addUsage(&totals, turnUsage)
		if turnUsage.CostUSD == nil {
			costKnown = false
		}
		if err := a.appendMessage(assistant); err != nil {
			return err
		}
		// message_end is observational: extensions may inspect each durable
		// assistant message without delaying or changing the agent loop on failure.
		_, _ = a.registry.RunHooksBestEffort(ctx, "message_end", map[string]any{
			"message": assistant, "stop_reason": response.StopReason, "turn": turn,
			"provider": requestProvider, "model": requestModel,
		})
		usage := &turnUsage
		contextUsage := a.contextUsageLocked()
		emit(Event{Type: "turn_end", Usage: usage, ContextUsage: &contextUsage, Message: &assistant, StopReason: response.StopReason})
		var delegatedTotals delegation.Usage
		calls := toolCalls(response.Content)
		outcomes := make([]map[string]any, 0, len(calls))
		if len(calls) != 0 {
			toolCtx := extension.WithContextToolResults(ctx, requestMessages)
			toolCtx = extension.WithSavedToolResults(toolCtx, requestMessages, savedToolResults)
			results := make([]model.Block, 0, len(calls))
			recordToolResult := func(call model.Block, result extension.ToolResult) {
				if delegated, ok := delegation.FromDetails(result.Details); ok {
					delegatedTotals = delegatedTotals.Add(delegated)
					running := delegatedTotals
					emit(Event{Type: "delegation_usage", DelegationUsage: &running})
				}
				outcomes = append(outcomes, map[string]any{"id": call.ID, "name": call.Name, "is_error": result.IsError, "duration_ms": result.DurationMS})
				results = append(results, model.Block{Type: "tool_result", ToolUseID: call.ID, Text: result.Content, IsError: result.IsError, Image: result.Image})
			}
			if len(calls) == 1 {
				recordToolResult(calls[0], a.executeTool(toolCtx, calls[0], emit))
			} else {
				for _, executed := range a.executeTools(toolCtx, calls, emit) {
					recordToolResult(executed.call, executed.result)
				}
			}
			if !delegatedTotals.Empty() {
				du := Usage{InputTokens: delegatedTotals.InputTokens, OutputTokens: delegatedTotals.OutputTokens,
					CacheReadTokens: delegatedTotals.CacheReadTokens, CacheWriteTokens: delegatedTotals.CacheWriteTokens,
					ReasoningTokens: delegatedTotals.ReasoningTokens, CostUSD: delegatedTotals.CostUSD}
				if delegatedTotals.CostUSD != nil {
					du.CostSource, du.PricingVersion = "delegated", "delegated"
				}
				addUsage(&totals, du)
				if delegatedTotals.CostUSD == nil {
					costKnown = false
				}
			}
			if err := a.appendMessage(model.Message{Role: "user", Content: results}); err != nil {
				if appendErr := a.appendUsage(response, delegatedTotals, a.cacheRetention, requestProvider, requestModel); appendErr != nil {
					return appendErr
				}
				return err
			}
			if err := a.applyPendingSwitchLocked(); err != nil {
				if appendErr := a.appendUsage(response, delegatedTotals, a.cacheRetention, requestProvider, requestModel); appendErr != nil {
					return appendErr
				}
				return err
			}
		}
		if err := a.appendUsage(response, delegatedTotals, a.cacheRetention, requestProvider, requestModel); err != nil {
			return err
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		complete, hookErr := a.registry.RunHooks(ctx, "turn_complete", map[string]any{"turn": turn, "stop_reason": response.StopReason, "usage": turnUsage, "total_usage": totals, "cost_known": costKnown, "tools": outcomes})
		if hookErr != nil {
			return hookErr
		}
		if err := checkBudget(); err != nil {
			return err
		}
		if halt, _ := complete["stop"].(bool); halt {
			stop = "extension_stop"
			return nil
		}
		if queued, ok := a.takeQueued("steer"); ok {
			maxTokenContinuations = 0
			if err := a.appendMessage(model.TextMessage("user", queued.Text)); err != nil {
				return err
			}
			continue
		}
		if len(calls) != 0 {
			maxTokenContinuations = 0
			continue
		}
		end, hookErr := a.registry.RunHooks(ctx, "agent_end", map[string]any{"stop_reason": response.StopReason, "turn": turn})
		if hookErr != nil {
			return hookErr
		}
		followUp, _ := end["follow_up"].(string)
		next, _, ok := a.settleOrTakeQueuedOr(followUp)
		if ok {
			maxTokenContinuations = 0
			if err := a.appendMessage(model.TextMessage("user", next.Text)); err != nil {
				return err
			}
			continue
		}
		if response.StopReason == "max_tokens" {
			if maxTokenContinuations >= maxConsecutiveTokenContinuations {
				return fmt.Errorf("%w after %d consecutive responses", ErrMaxTokenContinuations, maxTokenContinuations+1)
			}
			maxTokenContinuations++
			emit(Event{Type: "max_tokens_continue", Text: "Model reached its output limit; continuing automatically.", Attempt: maxTokenContinuations, MaxAttempts: maxConsecutiveTokenContinuations})
			if err := a.appendMessage(model.TextMessage("user", maxTokensContinuationMessage)); err != nil {
				return err
			}
			continue
		}
		return nil
	}
}

func assistantText(message model.Message) string {
	var parts []string
	for _, block := range message.Content {
		if block.Type == "text" && block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "")
}

func addUsage(total *Usage, current Usage) {
	total.InputTokens += current.InputTokens
	total.OutputTokens += current.OutputTokens
	total.CacheReadTokens += current.CacheReadTokens
	total.CacheWriteTokens += current.CacheWriteTokens
	total.ReasoningTokens += current.ReasoningTokens
	if current.CostUSD != nil {
		v := *current.CostUSD
		if total.CostUSD != nil {
			v += *total.CostUSD
		}
		total.CostUSD = &v
	}
	if current.ProviderCostUSD != nil {
		v := *current.ProviderCostUSD
		if total.ProviderCostUSD != nil {
			v += *total.ProviderCostUSD
		}
		total.ProviderCostUSD = &v
	}
	if current.EstimatedCostUSD != nil {
		v := *current.EstimatedCostUSD
		if total.EstimatedCostUSD != nil {
			v += *total.EstimatedCostUSD
		}
		total.EstimatedCostUSD = &v
	}
	if current.CostSource != "" {
		if total.CostSource == "" {
			total.CostSource = current.CostSource
		} else if total.CostSource != current.CostSource {
			total.CostSource = "mixed"
		}
	}
	if current.PricingVersion != "" {
		if total.PricingVersion == "" {
			total.PricingVersion = current.PricingVersion
		} else if total.PricingVersion != current.PricingVersion {
			total.PricingVersion = "mixed"
		}
	}
}

func (a *Agent) streamWithRetryMode(ctx context.Context, request model.Request, emit func(Event), forwardOutput bool) (model.Response, error, bool) {
	for attempt := 1; ; attempt++ {
		emitted := false
		response, err := a.provider.Stream(ctx, request, func(event model.StreamEvent) {
			touchIdleActivity(ctx)
			switch event.Type {
			case "text_delta", "thinking_delta":
				emitted = true
				if forwardOutput {
					emit(Event{Type: event.Type, Text: event.Text})
				}
			}
		})
		if err == nil {
			return response, nil, false
		}
		retryable, retryAfter := model.RetryInfo(err)
		// Retrying after visible output would duplicate content because provider
		// streams cannot be rolled back safely.
		if !retryable || emitted || attempt >= a.retry.MaxAttempts {
			var pe *model.ProviderError
			return model.Response{}, err, !emitted && errors.As(err, &pe) && pe.ContextOverflow()
		}
		delay := a.retryDelay(attempt, retryAfter)
		emit(Event{Type: "provider_retry", Text: err.Error(), Attempt: attempt + 1, MaxAttempts: a.retry.MaxAttempts, DelayMS: delay.Milliseconds()})
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return model.Response{}, ctx.Err(), false
		case <-timer.C:
		}
	}
}

func (a *Agent) retryDelay(failedAttempt int, retryAfter time.Duration) time.Duration {
	delay := a.retry.BaseDelay
	for i := 1; i < failedAttempt && delay < a.retry.MaxDelay; i++ {
		if delay > a.retry.MaxDelay/2 {
			delay = a.retry.MaxDelay
			break
		}
		delay *= 2
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > a.retry.MaxDelay {
		delay = a.retry.MaxDelay
	}
	// Full jitter avoids synchronized retries while retaining the configured
	// exponential ceiling. Server Retry-After remains a lower bound.
	floor := retryAfter
	if floor > delay {
		floor = delay
	}
	if delay > floor {
		delay = floor + time.Duration(rand.Int64N(int64(delay-floor)+1))
	}
	return delay
}

func decodeHookMessages(value any) ([]model.Message, bool) {
	if value == nil {
		return nil, false
	}
	data, err := json.Marshal(value)
	if err != nil {
		return nil, false
	}
	var messages []model.Message
	if json.Unmarshal(data, &messages) != nil {
		return nil, false
	}
	return messages, true
}

func toolCalls(blocks []model.Block) []model.Block {
	var calls []model.Block
	for _, block := range blocks {
		if block.Type == "tool_use" || block.Type == "function_call" {
			calls = append(calls, block)
		}
	}
	return calls
}

func (a *Agent) applyDelegationModelDefault(call *model.Block) {
	if call == nil || (call.Name != "run_subagent" && call.Name != "explore_codebase") {
		return
	}
	arguments := make(map[string]any)
	if len(call.Arguments) != 0 && json.Unmarshal(call.Arguments, &arguments) != nil {
		return
	}
	providerName := strings.TrimSpace(a.providerName)
	qualify := func(value string) string {
		value = strings.TrimSpace(value)
		if value == "" || providerName == "" || strings.Contains(value, "/") {
			return value
		}
		return providerName + "/" + value
	}

	modelName, _ := arguments["model"].(string)
	roleName, _ := arguments["role"].(string)
	hasRole := strings.TrimSpace(roleName) != ""
	if tasks, ok := arguments["tasks"].([]any); ok {
		for _, rawTask := range tasks {
			if task, ok := rawTask.(map[string]any); ok {
				if taskRole, _ := task["role"].(string); strings.TrimSpace(taskRole) != "" {
					hasRole = true
				}
			}
		}
	}
	if strings.TrimSpace(modelName) != "" {
		arguments["model"] = qualify(modelName)
	} else if !hasRole {
		if call.Name == "explore_codebase" {
			modelName = strings.TrimSpace(a.exploreModel)
			if modelName != "" {
				arguments["model"] = qualify(modelName)
			}
		}
		if modelName == "" {
			modelName = strings.TrimSpace(a.model)
			if modelName != "" {
				if providerName != "" {
					modelName = providerName + "/" + modelName
				}
				arguments["model"] = modelName
			}
		}
	}

	// Per-task explore overrides follow the same rule: an unqualified model is
	// resolved on the current parent provider, while provider/model remains an
	// explicit cross-provider selection. In a mixed batch, roleless tasks still
	// receive the configured explore/base default instead of losing it because
	// another task selected a role.
	if tasks, ok := arguments["tasks"].([]any); ok {
		_, hasBatchModel := arguments["model"]
		fallbackModel := strings.TrimSpace(a.exploreModel)
		if fallbackModel != "" {
			fallbackModel = qualify(fallbackModel)
		} else if fallbackModel = strings.TrimSpace(a.model); fallbackModel != "" && providerName != "" {
			fallbackModel = providerName + "/" + fallbackModel
		}
		for _, rawTask := range tasks {
			task, ok := rawTask.(map[string]any)
			if !ok {
				continue
			}
			if taskModel, _ := task["model"].(string); strings.TrimSpace(taskModel) != "" {
				task["model"] = qualify(taskModel)
				continue
			}
			taskRole, _ := task["role"].(string)
			if !hasBatchModel && strings.TrimSpace(roleName) == "" && strings.TrimSpace(taskRole) == "" && fallbackModel != "" {
				task["model"] = fallbackModel
			}
		}
	}
	if raw, err := json.Marshal(arguments); err == nil {
		call.Arguments = raw
	}
}

type executedTool struct {
	call   model.Block
	result extension.ToolResult
}

// executeTools honors providers' parallel tool-call responses while preserving
// result order for the next model request. Event callbacks are serialized so
// existing terminal and RPC consumers never need to handle concurrent calls.
func (a *Agent) executeTools(ctx context.Context, calls []model.Block, emit func(Event)) []executedTool {
	results := make([]executedTool, len(calls))

	var emitMu sync.Mutex
	serializedEmit := func(event Event) {
		emitMu.Lock()
		emit(event)
		emitMu.Unlock()
	}
	const parallelism = 8
	slots := make(chan struct{}, parallelism)
	var wg sync.WaitGroup
	for i, call := range calls {
		run := func() { results[i] = executedTool{call: call, result: a.executeTool(ctx, call, serializedEmit)} }
		if call.Name == "edit" || call.Name == "write" {
			wg.Wait()
			run()
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() { defer wg.Done(); defer func() { <-slots }(); run() }()
	}
	wg.Wait()
	return results
}

func (a *Agent) canRecoverToolResults() bool {
	tool, ok := a.registry.Tool(extension.ReadToolResultName)
	return ok && !tool.Deferred
}

func (a *Agent) executeTool(ctx context.Context, call model.Block, emit func(Event)) extension.ToolResult {
	fail := func(err error) extension.ToolResult {
		result := extension.ToolResult{Content: err.Error(), IsError: true}
		emit(Event{Type: "tool_end", ToolName: call.Name, ToolCallID: call.ID, Result: &result})
		return result
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if call.IsError {
		result := extension.ToolResult{Content: invalidToolCallInputMessage, IsError: true}
		emit(Event{Type: "tool_end", ToolName: call.Name, ToolCallID: call.ID, Result: &result})
		return result
	}
	a.applyDelegationModelDefault(&call)
	eventArgs := any(map[string]any{})
	if len(call.Arguments) != 0 {
		_ = json.Unmarshal(call.Arguments, &eventArgs)
	}
	intercepted, err := a.registry.RunHooks(ctx, "tool_call", map[string]any{
		"name": call.Name, "id": call.ID, "arguments": eventArgs,
	})
	if err != nil {
		return fail(err)
	}
	if denied, _ := intercepted["denied"].(bool); denied {
		reason, _ := intercepted["reason"].(string)
		if reason == "" {
			reason = "tool call denied by extension"
		}
		result := extension.ToolResult{Content: reason, IsError: true}
		_, _ = a.registry.RunHooksBestEffort(ctx, "tool_denied", map[string]any{
			"name": call.Name, "id": call.ID, "reason": reason,
		})
		emit(Event{Type: "tool_end", ToolName: call.Name, ToolCallID: call.ID, Result: &result})
		return result
	}
	if replacement, ok := intercepted["arguments"]; ok {
		if raw, marshalErr := json.Marshal(replacement); marshalErr == nil {
			call.Arguments = raw
		}
	}

	tool, ok := a.registry.Tool(call.Name)
	if !ok {
		result := extension.ToolResult{Content: fmt.Sprintf("unknown tool %q", call.Name), IsError: true}
		emit(Event{Type: "tool_end", ToolName: call.Name, ToolCallID: call.ID, Result: &result})
		return result
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	emit(Event{Type: "tool_start", ToolName: call.Name, ToolCallID: call.ID, Arguments: append(json.RawMessage(nil), call.Arguments...)})
	if _, err := a.registry.RunHooks(ctx, "tool_execution_start", map[string]any{"name": call.Name, "id": call.ID}); err != nil {
		return fail(err)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	started := time.Now()
	result, execErr := tool.Execute(ctx, call.Arguments, func(update string) {
		emit(Event{Type: "tool_update", ToolName: call.Name, ToolCallID: call.ID, ToolUpdateMode: tool.UpdateMode, Text: update})
	})
	elapsed := time.Since(started).Milliseconds()
	if execErr != nil {
		result = extension.ToolResult{Content: execErr.Error(), IsError: true}
	}
	result = extension.LimitToolResult(result)
	hookCtx := ctx
	cancelHook := func() {}
	if ctx.Err() != nil {
		hookCtx, cancelHook = context.WithTimeout(context.WithoutCancel(ctx), toolExecutionEndCleanupTimeout)
	}
	_, hookErr := a.registry.RunHooks(hookCtx, "tool_execution_end", map[string]any{
		"name": call.Name, "id": call.ID, "content": result.Content, "is_error": result.IsError, "duration_ms": elapsed,
	})
	cancelHook()
	if hookErr != nil {
		result = extension.ToolResult{Content: hookErr.Error(), IsError: true}
	}
	// Anthropic rejects error tool results with empty content. Preserve a useful
	// failure marker in provider-neutral history so new sessions are portable
	// across providers and can always be resumed.
	if result.IsError && strings.TrimSpace(result.Content) == "" {
		result.Content = "tool execution failed without an error message"
	}
	result.DurationMS = elapsed
	eventResult := result
	eventResult.Image = nil
	emit(Event{Type: "tool_end", DurationMS: elapsed, ToolName: call.Name, ToolCallID: call.ID, Result: &eventResult})
	return result
}
