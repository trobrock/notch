package monitor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/trobrock/notch/internal/process"
)

const githubChecksGrace = 2 * time.Minute

func (s *state) startGitHub(name string, args []string, prompt string, interval time.Duration) (*Monitor, error) {
	gh, err := exec.LookPath("gh")
	if err != nil {
		return nil, fmt.Errorf("start monitor: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var output lockedBuffer
	s.mu.Lock()
	s.next++
	id := fmt.Sprintf("mon-%d", s.next)
	m := &Monitor{ID: id, Name: name, Kind: kindTask, Command: "gh " + strings.Join(args, " "), Trigger: "exit", Prompt: prompt, Status: "running", StartedAt: time.Now(), output: &output, cancel: cancel}
	s.monitors[id] = m
	s.mu.Unlock()
	s.render()
	s.emitLifecycle("monitor_start", m)
	go func() {
		defer cancel()
		err, reason := runGitHubChecks(ctx, s.cwd, gh, args, min(interval, 30*time.Second), githubChecksGrace, &output)
		s.finish(m, err, output.String(), reason)
	}()
	return m, nil
}

func runGitHubChecks(ctx context.Context, cwd, gh string, args []string, retryInterval, grace time.Duration, output *lockedBuffer) (error, string) {
	var deadline time.Time
	for {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, gh, args...)
		cmd.Dir = cwd
		cmd.Stdout, cmd.Stderr = output, &stderr
		err := process.RunCommand(ctx, cmd)
		if cmd.Process != nil {
			_ = process.TerminateCommand(cmd)
		}
		if ctx.Err() != nil {
			return ctx.Err(), "monitor cancelled"
		}
		if !githubChecksNotReported(err, stderr.String()) {
			_, _ = output.Write(stderr.Bytes())
			if err != nil && stderr.Len() == 0 && cmd.Process == nil {
				fmt.Fprintln(output, err)
			}
			return err, "process exited"
		}
		if deadline.IsZero() {
			deadline = time.Now().Add(grace)
			fmt.Fprintf(output, "Waiting up to %s for GitHub to report checks.\n", grace)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			_, _ = output.Write(stderr.Bytes())
			return err, "no checks reported before the wait expired; check result is unknown"
		}
		timer := time.NewTimer(min(retryInterval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err(), "monitor cancelled"
		case <-timer.C:
		}
	}
}

func githubChecksNotReported(err error, stderr string) bool {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		return false
	}
	message := strings.TrimSpace(stderr)
	return strings.HasSuffix(message, "' branch") &&
		(strings.HasPrefix(message, "no checks reported on the '") || strings.HasPrefix(message, "no required checks reported on the '"))
}
