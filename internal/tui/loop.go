package tui

import (
	"context"
	"fmt"
	"strings"
	"time"
)

type promptLoop struct {
	task   string
	delay  time.Duration
	timer  *time.Timer
	next   time.Time
	passes int
}

func (a *App) stopLoop() {
	if l := a.state.loop; l != nil && l.timer != nil {
		l.timer.Stop()
	}
	a.state.loop = nil
}

func (a *App) loopTick() <-chan time.Time {
	l := a.state.loop
	if l == nil || l.timer == nil || a.state.activeModel || a.state.activeCommand || a.state.modal != nil {
		return nil
	}
	return l.timer.C
}

func (a *App) runLoopPass(ctx context.Context) {
	l := a.state.loop
	l.timer = nil
	l.passes++
	a.startPrompt(ctx, l.task, l.task)
}

func (a *App) loopCommand(ctx context.Context, args string) {
	l := a.state.loop
	switch args {
	case "", "status":
		if l == nil {
			a.addNotice("No active loop. Start with /loop 15m <task>", "notice")
			return
		}
		phase := "running"
		if l.timer != nil {
			phase = "next after " + l.next.Format(time.DateTime)
		}
		a.addNotice(fmt.Sprintf("Loop pass %d, %s, delay %s: %s", l.passes, phase, l.delay, l.task), "notice")
	case "stop":
		if l == nil {
			a.addNotice("No active loop", "notice")
			return
		}
		running := l.timer == nil
		a.stopLoop()
		if running && a.state.cancel != nil {
			a.state.cancel()
		}
		a.addNotice("Loop stopped", "notice")
	default:
		interval, task := slashParts(args)
		delay, err := time.ParseDuration(interval)
		switch {
		case l != nil:
			a.addNotice("A loop is already active. Use /loop stop first.", "error")
		case a.state.activeModel || a.state.activeCommand:
			a.addNotice("Wait for current work to finish before starting a loop.", "error")
		case err != nil || delay < time.Second || task == "" || strings.HasPrefix(args, "/") || strings.HasPrefix(task, "/"):
			a.addNotice("Usage: /loop 15m <plain text task> (minimum 1s)", "error")
		default:
			a.state.loop = &promptLoop{task: task, delay: delay}
			a.addNotice(fmt.Sprintf("Loop started. Waiting %s between passes. Use /loop stop to cancel.", delay), "notice")
			a.runLoopPass(ctx)
		}
	}
}
