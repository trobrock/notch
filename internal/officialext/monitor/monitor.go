// Package monitor implements official background process monitor extensions.
package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/process"
)

const (
	Source            = "official:monitor"
	maxOutput         = 16000
	wakeupOutput      = 2000
	maxCompleted      = 25
	lifecycleHookWait = 5 * time.Second
	kindTask          = "task"
	kindService       = "service"
	waitGuidance      = "Continue other useful work if available. Otherwise, do not call sleep or poll for status; finish your response. Events that wake the agent will continue it automatically."
)

type state struct {
	host     extension.Host
	registry *extension.Registry
	cwd      string
	mu       sync.Mutex
	next     int
	monitors map[string]*Monitor
}

type Monitor struct {
	ID, Name, Kind, Command, Trigger, Status, Pattern, Prompt string
	StartedAt                                                 time.Time
	CompletedAt                                               time.Time
	UpdatedAt                                                 time.Time
	output                                                    *lockedBuffer
	ExitCode                                                  int
	Output                                                    string
	DeliveryError                                             string
	cmd                                                       *exec.Cmd
	cancel                                                    context.CancelFunc
	triggered                                                 bool
	stopOnTrigger                                             bool
	stopRequested                                             bool
	timedOut                                                  bool
}

// active is called while holding state.mu. A trigger need not stop the process.
func (m *Monitor) active() bool {
	return m.CompletedAt.IsZero() && (m.Status == "running" || m.Status == "triggered")
}

type commandInput struct {
	Command        string `json:"command"`
	Name           string `json:"name,omitempty"`
	Kind           string `json:"kind,omitempty"`
	Trigger        string `json:"trigger,omitempty"`
	Pattern        string `json:"pattern,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
	StopOnTrigger  bool   `json:"stopOnTrigger,omitempty"`
	Prompt         string `json:"prompt,omitempty"`
}

func Register(registry *extension.Registry, host extension.Host) error {
	if registry == nil || host == nil {
		return errors.New("register monitor: registry and host are required")
	}
	s := &state{host: host, registry: registry, cwd: host.CWD(), monitors: map[string]*Monitor{}}
	for _, tool := range []extension.Tool{s.commandTool(), s.githubTool(), s.listTool(), s.stopTool()} {
		if err := registry.RegisterTool(tool); err != nil {
			return fmt.Errorf("register monitor: %w", err)
		}
	}
	registry.On("session_shutdown", Source, func(context.Context, map[string]any) (map[string]any, error) { s.close(); return nil, nil })
	return nil
}

func (s *state) commandTool() extension.Tool {
	return extension.Tool{Source: Source, Definition: model.ToolDefinition{
		Name: "monitor_command", Description: "Run a shell command in the background. Task triggers wake the agent. Service readiness and clean exit notify the UI only unless an explicit follow-up is needed. Timeouts and unexpected service failures wake the agent. Do not use sleep or polling to wait for it.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{
			"command": map[string]any{"type": "string", "minLength": 1}, "name": map[string]any{"type": "string"},
			"kind":    map[string]any{"type": "string", "enum": []string{kindTask, kindService}, "default": kindTask, "description": "Use task (default) for work that should finish, such as an export or tests. Use service for a long-lived process such as a dev server that should not keep the agent marked Working. A service does not need a prompt unless the agent should act on readiness or completion."},
			"trigger": map[string]any{"type": "string", "enum": []string{"exit", "output_match", "timeout"}},
			"pattern": map[string]any{"type": "string"}, "timeoutSeconds": map[string]any{"type": "integer", "minimum": 1, "maximum": 86400},
			"stopOnTrigger": map[string]any{"type": "boolean"}, "prompt": map[string]any{"type": "string", "description": "Action to take on the selected event; wakes the agent even for routine service events."},
		}, "required": []string{"command"}, "additionalProperties": false},
	}, Execute: func(_ context.Context, raw json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		input, err := decodeCommand(raw)
		if err != nil {
			return extension.ToolResult{}, err
		}
		monitor, err := s.start(input)
		if err != nil {
			return extension.ToolResult{}, err
		}
		s.mu.Lock()
		id, name, status, command, trigger := monitor.ID, monitor.Name, monitor.Status, monitor.Command, monitor.Trigger
		s.mu.Unlock()
		delivery := "The selected event wakes the agent."
		if input.Kind == kindService && input.Prompt == "" && input.Trigger != "timeout" {
			delivery = "Readiness and clean exit notify the UI only. Timeouts and unexpected failures wake the agent."
		}
		return extension.ToolResult{Content: fmt.Sprintf("Started monitor %s: %s (%s). %s %s", id, name, trigger, delivery, waitGuidance), Details: map[string]any{"id": id, "status": status, "command": command, "trigger": trigger, "kind": input.Kind}}, nil
	}}
}

func (s *state) githubTool() extension.Tool {
	return extension.Tool{Source: Source, Definition: model.ToolDefinition{
		Name: "monitor_github_pr_checks", Description: "Watch GitHub PR checks with gh and notify the agent when checks pass or fail, or if no checks are reported before the wait expires. Do not use sleep or polling to wait for them; the notification continues the agent automatically.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{
			"pr":   map[string]any{"type": "string", "description": "PR number, branch, or URL. Defaults to current branch."},
			"repo": map[string]any{"type": "string", "description": "Repository in OWNER/REPO form."},
			"name": map[string]any{"type": "string"}, "requiredOnly": map[string]any{"type": "boolean"},
			"failFast": map[string]any{"type": "boolean"}, "intervalSeconds": map[string]any{"type": "integer", "minimum": 10, "maximum": 3600},
			"prompt": map[string]any{"type": "string"},
		}, "additionalProperties": false},
	}, Execute: func(_ context.Context, raw json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		var input struct {
			PR              string `json:"pr"`
			Repo            string `json:"repo"`
			Name            string `json:"name"`
			RequiredOnly    bool   `json:"requiredOnly"`
			FailFast        bool   `json:"failFast"`
			IntervalSeconds int    `json:"intervalSeconds"`
			Prompt          string `json:"prompt"`
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&input); err != nil {
			return extension.ToolResult{}, err
		}
		if input.IntervalSeconds == 0 {
			input.IntervalSeconds = 30
		}
		if input.IntervalSeconds < 10 || input.IntervalSeconds > 3600 {
			return extension.ToolResult{}, errors.New("intervalSeconds must be between 10 and 3600")
		}
		args := []string{"pr", "checks"}
		if input.PR != "" {
			args = append(args, input.PR)
		}
		args = append(args, "--watch", "--interval", fmt.Sprint(input.IntervalSeconds))
		if input.RequiredOnly {
			args = append(args, "--required")
		}
		if input.FailFast {
			args = append(args, "--fail-fast")
		}
		if input.Repo != "" {
			args = append(args, "--repo", input.Repo)
		}
		name := input.Name
		if name == "" {
			name = "PR checks"
			if input.PR != "" {
				name += " " + input.PR
			}
		}
		prompt := input.Prompt
		if prompt == "" {
			prompt = "If checks failed, inspect the relevant logs and fix only failures caused by this PR or already in scope. For apparently unrelated failures, check the base revision; report the check as red and ask before expanding scope. Never bypass a required check. If checks passed, summarize the status. If no checks were reported, verify CI and required checks before drawing a conclusion."
		}
		monitor, err := s.startGitHub(name, args, prompt, time.Duration(input.IntervalSeconds)*time.Second)
		if err != nil {
			return extension.ToolResult{}, err
		}
		s.mu.Lock()
		id, monitorName, status, command := monitor.ID, monitor.Name, monitor.Status, monitor.Command
		s.mu.Unlock()
		return extension.ToolResult{Content: fmt.Sprintf("Started GitHub PR checks monitor %s: %s. %s", id, monitorName, waitGuidance), Details: map[string]any{"id": id, "status": status, "command": command, "kind": kindTask}}, nil
	}}
}

type listInput struct {
	ID            string `json:"id"`
	Status        string `json:"status"`
	Since         string `json:"since"`
	IncludeOutput bool   `json:"includeOutput"`
}

func (s *state) listTool() extension.Tool {
	return extension.Tool{Source: Source, Definition: model.ToolDefinition{Name: "list_monitors", Description: "List monitor status without polling. Defaults to active monitors; id or since includes all statuses unless status is specified. Use the returned snapshot as since to request only changes. Output requires an id.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"id":            map[string]any{"type": "string", "description": "Optional monitor ID."},
		"status":        map[string]any{"type": "string", "enum": []string{"running", "triggered", "completed", "failed", "cancelled", "all"}},
		"since":         map[string]any{"type": "string", "description": "Optional RFC3339 snapshot from a previous listing. Only changed monitors are returned; pruned history is not retained."},
		"includeOutput": map[string]any{"type": "boolean", "description": "Include the retained output tail for the specified id only; not the full log."},
	}, "additionalProperties": false}}, Execute: func(_ context.Context, raw json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		var input listInput
		if len(raw) > 0 {
			d := json.NewDecoder(bytes.NewReader(raw))
			d.DisallowUnknownFields()
			if err := d.Decode(&input); err != nil {
				return extension.ToolResult{}, err
			}
		}
		if input.IncludeOutput && input.ID == "" {
			return extension.ToolResult{}, errors.New("includeOutput requires a monitor id; list summaries first")
		}
		switch input.Status {
		case "", "running", "triggered", "completed", "failed", "cancelled", "all":
		default:
			return extension.ToolResult{}, fmt.Errorf("invalid status %q", input.Status)
		}
		var since time.Time
		if input.Since != "" {
			var err error
			since, err = time.Parse(time.RFC3339Nano, input.Since)
			if err != nil {
				return extension.ToolResult{}, fmt.Errorf("invalid since: %w", err)
			}
		}
		return s.list(input, since)
	}}
}

func (s *state) stopTool() extension.Tool {
	return extension.Tool{Source: Source, Definition: model.ToolDefinition{Name: "stop_monitor", Description: "Stop a running monitor by ID.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string", "minLength": 1}}, "required": []string{"id"}, "additionalProperties": false}}, Execute: func(_ context.Context, raw json.RawMessage, _ func(string)) (extension.ToolResult, error) {
		var input struct {
			ID string `json:"id"`
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&input); err != nil {
			return extension.ToolResult{}, err
		}
		if err := s.stop(input.ID); err != nil {
			return extension.ToolResult{}, err
		}
		return extension.ToolResult{Content: "Stopped monitor " + input.ID, Details: map[string]any{"id": input.ID}}, nil
	}}
}

func decodeCommand(raw json.RawMessage) (commandInput, error) {
	var input commandInput
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&input); err != nil {
		return input, err
	}
	input.Command = strings.TrimSpace(input.Command)
	input.Prompt = strings.TrimSpace(input.Prompt)
	if input.Command == "" {
		return input, errors.New("command must not be empty")
	}
	if input.Kind == "" {
		input.Kind = kindTask
	}
	if input.Kind != kindTask && input.Kind != kindService {
		return input, fmt.Errorf("invalid kind %q", input.Kind)
	}
	if input.Trigger == "" {
		input.Trigger = "exit"
	}
	if input.Trigger != "exit" && input.Trigger != "output_match" && input.Trigger != "timeout" {
		return input, fmt.Errorf("invalid trigger %q", input.Trigger)
	}
	if input.Trigger == "output_match" && input.Pattern == "" {
		return input, errors.New("pattern is required for output_match")
	}
	if input.Pattern != "" {
		if _, err := regexp.Compile(input.Pattern); err != nil {
			return input, fmt.Errorf("invalid pattern: %w", err)
		}
	}
	if input.Trigger == "timeout" && input.TimeoutSeconds < 1 {
		return input, errors.New("timeoutSeconds is required for timeout")
	}
	if input.TimeoutSeconds < 0 || input.TimeoutSeconds > 86400 {
		return input, errors.New("timeoutSeconds must be between 1 and 86400")
	}
	return input, nil
}

func (s *state) start(input commandInput) (*Monitor, error) {
	s.mu.Lock()
	s.next++
	id := fmt.Sprintf("mon-%d", s.next)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := shellCommand(ctx, input.Command)
	process.ConfigureCommand(cmd)
	cmd.Dir = s.cwd
	var output lockedBuffer
	if input.Trigger == "output_match" {
		output.changed = make(chan struct{}, 1)
	}
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start monitor: %w", err)
	}
	m := &Monitor{ID: id, Name: input.Name, Kind: input.Kind, Command: input.Command, Trigger: input.Trigger, Pattern: input.Pattern, Prompt: input.Prompt, Status: "running", StartedAt: time.Now(), output: &output, cmd: cmd, cancel: cancel, stopOnTrigger: input.StopOnTrigger}
	if m.Name == "" {
		m.Name = input.Command
	}
	s.mu.Lock()
	s.monitors[id] = m
	s.mu.Unlock()
	s.render()
	s.emitLifecycle("monitor_start", m)
	go s.watch(m, &output, input.TimeoutSeconds)
	return m, nil
}

func (s *state) watch(m *Monitor, output *lockedBuffer, timeoutSeconds int) {
	defer m.cancel()
	done := make(chan error, 1)
	go func() { done <- m.cmd.Wait() }()
	var timer <-chan time.Time
	if timeoutSeconds > 0 {
		t := time.NewTimer(time.Duration(timeoutSeconds) * time.Second)
		defer t.Stop()
		timer = t.C
	}
	// Batch output notifications with a one-shot timer, armed only by a write.
	// This bounds rescanning frequency without any idle polling. Match the full
	// stream so regexes spanning writes retain their existing semantics.
	var pattern *regexp.Regexp
	updates := output.changed
	if m.Trigger == "output_match" {
		pattern = regexp.MustCompile(m.Pattern)
	}
	checkOutput := func(processExited bool) {
		if pattern != nil {
			text := output.String()
			if pattern.MatchString(text) {
				s.trigger(m, "output matched /"+m.Pattern+"/", text, false, !processExited && m.stopOnTrigger)
				pattern = nil
				updates = nil
			}
		}
	}
	var matchTimer *time.Timer
	var matchTick <-chan time.Time
	defer func() {
		if matchTimer != nil {
			matchTimer.Stop()
		}
	}()
	for {
		select {
		case err := <-done:
			// Wait only proves the direct process exited. Clean up any children
			// that are still in the process group before completing the monitor.
			_ = process.TerminateCommand(m.cmd)
			// Wait may win the select before the final output notification.
			checkOutput(true)
			s.finish(m, err, output.String(), "process exited")
			return
		case <-updates:
			if matchTimer == nil {
				matchTimer = time.NewTimer(100 * time.Millisecond)
			} else {
				matchTimer.Reset(100 * time.Millisecond)
			}
			matchTick = matchTimer.C
			updates = nil
		case <-matchTick:
			// Drain writes already covered by this snapshot before scanning.
			select {
			case <-output.changed:
			default:
			}
			checkOutput(false)
			matchTick = nil
			if pattern != nil {
				updates = output.changed
			}
		case <-timer:
			s.trigger(m, fmt.Sprintf("timeout after %d seconds", timeoutSeconds), output.String(), true, m.stopOnTrigger)
			pattern = nil
			updates = nil
			matchTick = nil
			if matchTimer != nil {
				matchTimer.Stop()
			}
			timer = nil
		}
	}
}

func (s *state) trigger(m *Monitor, reason, output string, timeout, stop bool) {
	s.mu.Lock()
	if !m.active() || (m.triggered && (!timeout || m.Kind != kindService || m.stopRequested)) {
		s.mu.Unlock()
		return
	}
	wake := m.Kind != kindService || timeout || m.Prompt != ""
	includePrompt := !m.triggered
	m.triggered = true
	m.timedOut = timeout
	m.stopRequested = stop
	m.UpdatedAt = time.Now()
	if m.Trigger != "exit" {
		m.Status = "triggered"
	}
	s.mu.Unlock()
	if stop {
		m.cancel()
	}
	if wake {
		s.wakeup(m, reason, output, includePrompt)
	} else {
		s.notice(m, reason)
	}
	s.render()
}

func (s *state) finish(m *Monitor, err error, output, reason string) {
	s.mu.Lock()
	emitEnd := m.CompletedAt.IsZero()
	m.CompletedAt = time.Now()
	m.UpdatedAt = m.CompletedAt
	m.Output = tail(output, maxOutput)
	m.output = nil // Completed listings use the bounded retained tail.
	m.ExitCode = 0
	if err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) {
			m.ExitCode = e.ExitCode()
		} else {
			m.ExitCode = 1
		}
	}
	intentionalStop := m.stopRequested && (m.ExitCode == -1 || errors.Is(err, context.Canceled) || (runtime.GOOS == "windows" && m.ExitCode == 1))
	if m.Status != "cancelled" {
		if m.ExitCode == 0 || (m.Kind == kindService && intentionalStop && !m.timedOut) {
			m.Status = "completed"
		} else {
			m.Status = "failed"
		}
	}
	wake, notice := false, false
	if m.Status != "cancelled" {
		if m.Kind == kindService {
			wake = !intentionalStop && (m.ExitCode != 0 || (!m.triggered && m.Trigger == "exit" && m.Prompt != ""))
			notice = !m.stopRequested && !m.timedOut && !wake
		} else {
			wake = !m.triggered && (m.Trigger == "exit" || m.ExitCode != 0)
		}
	}
	includePrompt := !m.triggered
	s.pruneLocked()
	s.mu.Unlock()
	if emitEnd {
		s.emitLifecycle("monitor_end", m)
	}
	if wake {
		s.wakeup(m, reason, m.Output, includePrompt)
	} else if notice {
		s.notice(m, reason)
	}
	s.render()
}
func (s *state) notice(m *Monitor, reason string) {
	s.host.Notify(fmt.Sprintf("Monitor %s (%s): %s", m.ID, m.Name, reason), "notice")
}

func (s *state) wakeup(m *Monitor, reason, output string, includePrompt bool) {
	s.mu.Lock()
	message := fmt.Sprintf("Monitor triggered: %s (%s)\n\nReason: %s\nCommand: %s\nStatus: %s\nExit code: %d\n\nRecent output (tail only):\n%s\n\nFor a longer tail, use list_monitors with id %q and includeOutput: true.", m.Name, m.ID, reason, m.Command, m.Status, m.ExitCode, tail(output, wakeupOutput), m.ID)
	if includePrompt && m.Prompt != "" {
		message += "\n\nRequested follow-up:\n" + m.Prompt
	}
	s.mu.Unlock()
	err := s.host.FollowUp(message)
	s.mu.Lock()
	m.UpdatedAt = time.Now()
	if err != nil {
		m.DeliveryError = err.Error()
	} else {
		m.DeliveryError = ""
	}
	s.mu.Unlock()
	if err != nil {
		s.host.Notify(fmt.Sprintf("monitor %s completed but could not wake the agent: %v", m.ID, err), "warning")
	}
}
func (s *state) stop(id string) error {
	s.mu.Lock()
	m := s.monitors[id]
	if m == nil {
		s.mu.Unlock()
		return fmt.Errorf("monitor %s not found", id)
	}
	if !m.active() {
		s.mu.Unlock()
		return fmt.Errorf("monitor %s is not running", id)
	}
	m.Status = "cancelled"
	m.CompletedAt = time.Now()
	m.UpdatedAt = m.CompletedAt
	s.mu.Unlock()
	m.cancel()
	s.emitLifecycle("monitor_end", m)
	s.render()
	return nil
}
func (s *state) list(input listInput, since time.Time) (extension.ToolResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Capture before reading output: a concurrent write may appear in this and
	// the next listing, but can never be lost between snapshots.
	snapshot := time.Now().UTC().Format(time.RFC3339Nano)
	if input.ID != "" && s.monitors[input.ID] == nil {
		return extension.ToolResult{}, fmt.Errorf("monitor %s not found", input.ID)
	}
	status := input.Status
	if status == "" && input.ID == "" && input.Since == "" {
		status = "active"
	}
	items := make([]*Monitor, 0, len(s.monitors))
	for _, m := range s.monitors {
		items = append(items, m)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].StartedAt.After(items[j].StartedAt) })
	var parts []string
	for _, m := range items {
		if input.ID != "" && input.ID != m.ID {
			continue
		}
		if status == "active" {
			if !m.active() {
				continue
			}
		} else if status != "" && status != "all" && status != m.Status {
			continue
		}
		updated := m.UpdatedAt
		if m.StartedAt.After(updated) {
			updated = m.StartedAt
		}
		output := m.Output
		if m.output != nil {
			text, written := m.output.snapshot(input.IncludeOutput)
			if written.After(updated) {
				updated = written
			}
			if input.IncludeOutput {
				output = text
			}
		}
		if !since.IsZero() && !updated.After(since) {
			continue
		}
		line := fmt.Sprintf("%s [%s] %s", m.ID, m.Status, m.Name)
		if m.Kind == kindService {
			line += " (service)"
		}
		if m.DeliveryError != "" {
			line += "\nWake-up delivery failed: " + m.DeliveryError
		}
		if input.IncludeOutput {
			line += "\nCommand: " + m.Command + "\nRecent output (tail only):\n" + output
		}
		parts = append(parts, line)
	}
	if len(parts) == 0 {
		parts = append(parts, "No matching monitors.")
	}
	return extension.ToolResult{Content: strings.Join(parts, "\n\n") + "\n\nSnapshot: " + snapshot, Details: map[string]any{"snapshot": snapshot}}, nil
}
func (s *state) render() {
	s.mu.Lock()
	var lines []string
	for _, m := range s.monitors {
		if m.active() {
			lines = append(lines, "● "+m.ID+" "+m.Name)
		}
	}
	sort.Strings(lines)
	s.mu.Unlock()
	if len(lines) == 0 {
		s.host.SetStatus("monitor", "")
		s.host.SetPanel("monitor", "", nil)
	} else {
		s.host.SetStatus("monitor", fmt.Sprintf("monitors: %d", len(lines)))
		s.host.SetPanel("monitor", "Monitors", lines)
	}
}
func (s *state) emitLifecycle(event string, changed *Monitor) {
	s.mu.Lock()
	monitor := monitorPayload(changed)
	active := make([]map[string]any, 0, len(s.monitors))
	for _, m := range s.monitors {
		if m.active() {
			active = append(active, monitorPayload(m))
		}
	}
	s.mu.Unlock()
	sort.Slice(active, func(i, j int) bool { return active[i]["id"].(string) < active[j]["id"].(string) })

	ctx, cancel := context.WithTimeout(context.Background(), lifecycleHookWait)
	defer cancel()
	if _, err := s.registry.RunHooksBestEffort(ctx, event, map[string]any{
		"monitor":  monitor,
		"active":   len(active) > 0,
		"monitors": active,
	}); err != nil {
		s.host.Notify(fmt.Sprintf("%s hook failed: %v", event, err), "warning")
	}
}

func monitorPayload(m *Monitor) map[string]any {
	payload := map[string]any{
		"id":         m.ID,
		"name":       m.Name,
		"kind":       m.Kind,
		"command":    m.Command,
		"trigger":    m.Trigger,
		"status":     m.Status,
		"started_at": m.StartedAt.Format(time.RFC3339Nano),
	}
	if !m.CompletedAt.IsZero() {
		payload["completed_at"] = m.CompletedAt.Format(time.RFC3339Nano)
		payload["exit_code"] = m.ExitCode
	}
	return payload
}

func (s *state) close() {
	s.mu.Lock()
	var active []*Monitor
	now := time.Now()
	for _, m := range s.monitors {
		if m.active() {
			m.Status = "cancelled"
			m.CompletedAt = now
			m.UpdatedAt = now
			active = append(active, m)
		}
	}
	s.mu.Unlock()
	for _, m := range active {
		m.cancel()
		s.emitLifecycle("monitor_end", m)
	}
	s.host.SetStatus("monitor", "")
	s.host.SetPanel("monitor", "", nil)
}
func (s *state) pruneLocked() {
	var done []*Monitor
	for _, m := range s.monitors {
		if !m.active() {
			done = append(done, m)
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].CompletedAt.After(done[j].CompletedAt) })
	if len(done) <= maxCompleted {
		return
	}
	for _, m := range done[maxCompleted:] {
		delete(s.monitors, m.ID)
	}
}
func tail(value string, limit int) string {
	r := []rune(value)
	if len(r) > limit {
		r = r[len(r)-limit:]
	}
	return strings.TrimSpace(string(r))
}
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.CommandContext(ctx, "cmd.exe", "/C", command)
	}
	return exec.CommandContext(ctx, "/bin/sh", "-c", command)
}

type lockedBuffer struct {
	mu        sync.Mutex
	b         bytes.Buffer
	changed   chan struct{}
	updatedAt time.Time
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.b.Write(p)
	if n > 0 {
		b.updatedAt = time.Now()
		if b.changed != nil {
			select {
			case b.changed <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func (b *lockedBuffer) snapshot(includeOutput bool) (string, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var text string
	if includeOutput {
		text = tail(b.b.String(), maxOutput)
	}
	return text, b.updatedAt
}
