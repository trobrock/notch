package extension

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"unicode/utf8"

	"github.com/trobrock/notch/internal/model"
)

const MaxToolResultBytes = 50 * 1024

// LimitToolResult bounds untrusted extension and MCP result text while keeping
// both the beginning and end, where summaries and terminal errors commonly live.
func LimitToolResult(result ToolResult) ToolResult {
	if len(result.Content) <= MaxToolResultBytes {
		return result
	}
	head := MaxToolResultBytes * 65 / 100
	tail := MaxToolResultBytes - head
	result.Content = result.Content[:validUTF8Prefix(result.Content, head)] +
		fmt.Sprintf("\n\n[tool output truncated: %d bytes total]\n\n", len(result.Content)) +
		result.Content[len(result.Content)-validUTF8Suffix(result.Content, tail):]
	return result
}

func validUTF8Prefix(value string, limit int) int {
	if limit >= len(value) {
		return len(value)
	}
	for limit > 0 && !utf8.ValidString(value[:limit]) {
		limit--
	}
	return limit
}
func validUTF8Suffix(value string, limit int) int {
	if limit >= len(value) {
		return len(value)
	}
	for limit > 0 && !utf8.ValidString(value[len(value)-limit:]) {
		limit--
	}
	return limit
}

type ToolResult struct {
	DurationMS int64          `json:"duration_ms,omitempty"`
	Content    string         `json:"content"`
	Image      *model.Image   `json:"-"`
	IsError    bool           `json:"is_error,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
}

type ToolHandler func(ctx context.Context, args json.RawMessage, onUpdate func(string)) (ToolResult, error)

type Tool struct {
	// Deferred hides only the schema until discovery. It is not a permission boundary.
	Deferred bool

	Definition model.ToolDefinition
	Execute    ToolHandler
	Source     string
	// UpdateMode controls how frontends present successive progress updates.
	// Empty values append for backward compatibility; "replace" keeps only the
	// latest transient status while the tool is running.
	UpdateMode string
}

type HookHandler func(ctx context.Context, event map[string]any) (map[string]any, error)

type CommandHandler func(ctx context.Context, args string) (string, error)

type Command struct {
	Name                string
	Description         string
	AllowWhileStreaming bool
	// AllowWhileStreamingArgs permits only selected argument forms while a
	// model run is active. It is consulted when AllowWhileStreaming is false.
	AllowWhileStreamingArgs func(args string) bool
	Execute                 CommandHandler
	Source                  string
}

// Host contains privileged operations available to extensions. Implementations may
// restrict these methods per extension in the future.
type ModelInfo struct {
	Provider      string `json:"provider"`
	ID            string `json:"id"`
	Name          string `json:"name,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	Reasoning     bool   `json:"reasoning,omitempty"`
	Source        string `json:"source,omitempty"`
}

type Host interface {
	CWD() string
	Exec(ctx context.Context, command string, args []string) (stdout, stderr string, exitCode int, err error)
	Input(ctx context.Context, prompt, placeholder string) (string, error)
	Select(ctx context.Context, prompt string, options []string) (string, error)
	Notify(message, level string)
	// FollowUp delivers a synthetic user message when the active agent becomes
	// idle, or starts a new prompt when it is already idle.
	FollowUp(message string) error
	// Handoff delivers a synthetic user message after the active run. When
	// fresh is true, conversation context is durably reset first.
	Handoff(message string, fresh bool) error
	// SetActiveTools replaces the model-visible tool set. Nil restores all
	// registered tools; an empty non-nil slice disables every tool.
	SetActiveTools(names []string) error
	// SwitchModel changes the provider/model used for subsequent turns while
	// preserving the current conversation. Empty provider keeps the current one.
	SwitchModel(ctx context.Context, provider, model string) (actualProvider string, contextWindow int, err error)
	// ListModels returns available models for one provider or all providers.
	ListModels(ctx context.Context, provider string, refresh bool) ([]ModelInfo, error)
	// SessionID returns the active durable session ID, or empty when session
	// persistence is disabled.
	SessionID() string
	// AppendSessionEntry durably appends extension-owned JSON data to the
	// current session. kind is scoped to the calling extension by convention.
	// When expectedSessionID is non-empty, the append fails if the active
	// session has changed, preventing stale background work from crossing sessions.
	AppendSessionEntry(expectedSessionID, kind string, data any) error
	// SessionEntries returns data from current-session entries with the exact
	// kind. Returned JSON values are independent snapshots.
	SessionEntries(kind string) ([]json.RawMessage, error)
	// EditorText returns the current prompt composer text. It may be unavailable
	// in hosts without an interactive composer.
	EditorText(ctx context.Context) (string, error)
	// SetEditorText replaces the current prompt composer text.
	SetEditorText(ctx context.Context, text string) error
	// SetStatus publishes a short keyed status for persistent UI display. An
	// empty value removes the status. Headless hosts may expose it as an event.
	SetStatus(key, value string)
	// SetPanel publishes a keyed, non-interactive panel. Empty title and lines
	// remove it. Hosts without a panel UI may ignore or expose it as an event.
	SetPanel(key, title string, lines []string)
}

type namedHook struct {
	source  string
	handler HookHandler
	owner   *registrationOwner
}

// HookRegistration describes one hook in a registration batch.
type HookRegistration struct {
	Event   string
	Source  string
	Handler HookHandler
}

// Batch is a set of registry entries that must be installed atomically.
type Batch struct {
	Tools    []Tool
	Commands []Command
	Hooks    []HookRegistration
}

type registrationOwner struct {
	once sync.Once
}

// Registration owns the entries installed by RegisterBatch. Close atomically
// unregisters only entries still owned by this registration and is idempotent.
type Registration struct {
	registry *Registry
	owner    *registrationOwner
}

// Close unregisters this registration's entries.
func (registration *Registration) Close() error {
	if registration == nil || registration.registry == nil || registration.owner == nil {
		return nil
	}
	registration.owner.once.Do(func() {
		r := registration.registry
		r.mu.Lock()
		defer r.mu.Unlock()
		for name, owner := range r.toolOwners {
			if owner == registration.owner {
				delete(r.tools, name)
				delete(r.toolOwners, name)
			}
		}
		for name, owner := range r.commandOwners {
			if owner == registration.owner {
				delete(r.commands, name)
				delete(r.commandOwners, name)
			}
		}
		for event, hooks := range r.hooks {
			kept := hooks[:0]
			for _, hook := range hooks {
				if hook.owner != registration.owner {
					kept = append(kept, hook)
				}
			}
			if len(kept) == 0 {
				delete(r.hooks, event)
			} else {
				r.hooks[event] = kept
			}
		}
	})
	return nil
}

type Registry struct {
	mu            sync.RWMutex
	tools         map[string]Tool
	toolOwners    map[string]*registrationOwner
	activeTools   map[string]bool
	commands      map[string]Command
	commandOwners map[string]*registrationOwner
	hooks         map[string][]namedHook
}

func NewRegistry() *Registry {
	return &Registry{
		tools: map[string]Tool{}, toolOwners: map[string]*registrationOwner{},
		commands: map[string]Command{}, commandOwners: map[string]*registrationOwner{},
		hooks: map[string][]namedHook{},
	}
}

func (r *Registry) initLocked() {
	if r.tools == nil {
		r.tools = map[string]Tool{}
	}
	if r.toolOwners == nil {
		r.toolOwners = map[string]*registrationOwner{}
	}
	if r.commands == nil {
		r.commands = map[string]Command{}
	}
	if r.commandOwners == nil {
		r.commandOwners = map[string]*registrationOwner{}
	}
	if r.hooks == nil {
		r.hooks = map[string][]namedHook{}
	}
}

// RegisterBatch validates and installs all entries in batch under one registry
// lock. If validation fails, no entry is installed.
func (r *Registry) RegisterBatch(batch Batch) (*Registration, error) {
	if r == nil {
		return nil, errors.New("extension registry is nil")
	}
	seenTools := make(map[string]struct{}, len(batch.Tools))
	for _, tool := range batch.Tools {
		name := tool.Definition.Name
		if name == "" || tool.Execute == nil {
			return nil, errors.New("tool requires a name and execute function")
		}
		if _, exists := seenTools[name]; exists {
			return nil, fmt.Errorf("tool %q appears more than once in registration batch", name)
		}
		seenTools[name] = struct{}{}
	}
	seenCommands := make(map[string]struct{}, len(batch.Commands))
	for _, command := range batch.Commands {
		if command.Name == "" || command.Execute == nil {
			return nil, errors.New("command requires a name and execute function")
		}
		if _, exists := seenCommands[command.Name]; exists {
			return nil, fmt.Errorf("command %q appears more than once in registration batch", command.Name)
		}
		seenCommands[command.Name] = struct{}{}
	}
	for _, hook := range batch.Hooks {
		if hook.Event == "" || hook.Handler == nil {
			return nil, errors.New("hook requires an event and handler")
		}
	}

	owner := &registrationOwner{}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked()
	for _, tool := range batch.Tools {
		if old, exists := r.tools[tool.Definition.Name]; exists {
			return nil, fmt.Errorf("tool %q already registered by %s", tool.Definition.Name, old.Source)
		}
	}
	for _, command := range batch.Commands {
		if old, exists := r.commands[command.Name]; exists {
			return nil, fmt.Errorf("command %q already registered by %s", command.Name, old.Source)
		}
	}
	for _, tool := range batch.Tools {
		r.tools[tool.Definition.Name] = tool
		r.toolOwners[tool.Definition.Name] = owner
	}
	for _, command := range batch.Commands {
		r.commands[command.Name] = command
		r.commandOwners[command.Name] = owner
	}
	for _, hook := range batch.Hooks {
		r.hooks[hook.Event] = append(r.hooks[hook.Event], namedHook{source: hook.Source, handler: hook.Handler, owner: owner})
	}
	return &Registration{registry: r, owner: owner}, nil
}

func (r *Registry) RegisterTool(tool Tool) error {
	if tool.Definition.Name == "" || tool.Execute == nil {
		return errors.New("tool requires a name and execute function")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked()
	if old, ok := r.tools[tool.Definition.Name]; ok {
		return fmt.Errorf("tool %q already registered by %s", tool.Definition.Name, old.Source)
	}
	r.tools[tool.Definition.Name] = tool
	delete(r.toolOwners, tool.Definition.Name)
	return nil
}

// RestrictTools removes every tool not named in names. It returns requested
// names which were not registered. An empty list disables all tools.
func (r *Registry) RestrictTools(names []string) []string {
	allowed := make(map[string]bool, len(names))
	for _, name := range names {
		allowed[name] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.tools {
		if !allowed[name] {
			delete(r.tools, name)
			delete(r.toolOwners, name)
		} else {
			tool := r.tools[name]
			tool.Deferred = false
			r.tools[name] = tool
		}
	}
	var missing []string
	for name := range allowed {
		if _, ok := r.tools[name]; !ok {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return missing
}

// RemoveTools disables named tools and returns names which were not registered.
func (r *Registry) RemoveTools(names []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var missing []string
	for _, name := range names {
		if _, ok := r.tools[name]; !ok {
			missing = append(missing, name)
			continue
		}
		delete(r.tools, name)
		delete(r.toolOwners, name)
	}
	sort.Strings(missing)
	return missing
}

func (r *Registry) RegisterCommand(command Command) error {
	if command.Name == "" || command.Execute == nil {
		return errors.New("command requires a name and execute function")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked()
	if old, ok := r.commands[command.Name]; ok {
		return fmt.Errorf("command %q already registered by %s", command.Name, old.Source)
	}
	r.commands[command.Name] = command
	delete(r.commandOwners, command.Name)
	return nil
}

func (r *Registry) On(event, source string, handler HookHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initLocked()
	r.hooks[event] = append(r.hooks[event], namedHook{source: source, handler: handler})
}

func (r *Registry) SetActiveTools(names []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if names == nil {
		r.activeTools = nil
		return nil
	}
	active := make(map[string]bool, len(names))
	var missing []string
	for _, name := range names {
		if _, ok := r.tools[name]; !ok {
			missing = append(missing, name)
			continue
		}
		tool := r.tools[name]
		tool.Deferred = false
		r.tools[name] = tool
		active[name] = true
	}
	r.activeTools = active
	sort.Strings(missing)
	return missing
}

func (r *Registry) ActiveToolNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.activeTools == nil {
		return nil
	}
	names := make([]string, 0, len(r.activeTools))
	for name := range r.activeTools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (r *Registry) Tool(name string) (Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.tools[name]
	if ok && r.activeTools != nil && !r.activeTools[name] {
		return Tool{}, false
	}
	return t, ok
}

func (r *Registry) Tools() []Tool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Tool, 0, len(r.tools))
	for name, tool := range r.tools {
		if r.activeTools != nil && !r.activeTools[name] {
			continue
		}
		out = append(out, tool)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Definition.Name < out[j].Definition.Name })
	return out
}

func (r *Registry) Definitions() []model.ToolDefinition {
	tools := r.Tools()
	out := make([]model.ToolDefinition, 0, len(tools))
	for _, tool := range tools {
		if !tool.Deferred {
			out = append(out, tool.Definition)
		}
	}
	return out
}

func (r *Registry) Command(name string) (Command, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.commands[name]
	return c, ok
}

func (r *Registry) Commands() []Command {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Command, 0, len(r.commands))
	for _, command := range r.commands {
		out = append(out, command)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// RunHooks passes one mutable event through handlers in registration order.
// Every handler sees the merged result of all earlier handlers.
func (r *Registry) RunHooks(ctx context.Context, name string, event map[string]any) (map[string]any, error) {
	r.mu.RLock()
	hooks := append([]namedHook(nil), r.hooks[name]...)
	r.mu.RUnlock()
	if event == nil {
		event = map[string]any{}
	}
	for _, hook := range hooks {
		stopped, _ := event["stop"].(bool)
		reason, hadReason := event["stop_reason"]
		result, err := hook.handler(ctx, event)
		restoreStickyStop(event, stopped, reason, hadReason)
		if err != nil {
			return event, fmt.Errorf("%s hook from %s: %w", name, hook.source, err)
		}
		mergeHookResult(event, result)
	}
	return event, nil
}

// RunHooksBestEffort invokes every registered handler even when an earlier
// handler fails. It is intended for shutdown paths where one broken extension
// must not prevent the remaining extensions from cleaning up.
func (r *Registry) RunHooksBestEffort(ctx context.Context, name string, event map[string]any) (map[string]any, error) {
	r.mu.RLock()
	hooks := append([]namedHook(nil), r.hooks[name]...)
	r.mu.RUnlock()
	if event == nil {
		event = map[string]any{}
	}
	var hookErrors []error
	for _, hook := range hooks {
		stopped, _ := event["stop"].(bool)
		reason, hadReason := event["stop_reason"]
		result, err := hook.handler(ctx, event)
		restoreStickyStop(event, stopped, reason, hadReason)
		if err != nil {
			hookErrors = append(hookErrors, fmt.Errorf("%s hook from %s: %w", name, hook.source, err))
			continue
		}
		mergeHookResult(event, result)
	}
	return event, errors.Join(hookErrors...)
}

func restoreStickyStop(event map[string]any, stopped bool, reason any, hadReason bool) {
	if !stopped {
		return
	}
	event["stop"] = true
	if hadReason {
		event["stop_reason"] = reason
	} else {
		delete(event, "stop_reason")
	}
}

func mergeHookResult(event, result map[string]any) {
	stopped, _ := event["stop"].(bool)
	for key, value := range result {
		if stopped && (key == "stop" || key == "stop_reason") {
			continue
		}
		event[key] = value
	}
}

// RevealTools makes schemas visible without granting access. Removed or inactive
// tools cannot be revealed. Returned names were unavailable at the time of reveal.
func (r *Registry) RevealTools(names []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var missing []string
	for _, name := range names {
		tool, ok := r.tools[name]
		if !ok || (r.activeTools != nil && !r.activeTools[name]) {
			missing = append(missing, name)
			continue
		}
		tool.Deferred = false
		r.tools[name] = tool
	}
	sort.Strings(missing)
	return missing
}
