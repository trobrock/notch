package tui

import (
	"context"
	"testing"
	"time"

	"github.com/trobrock/notch/internal/extension"
)

func TestLoopRepeatsOnlyAfterCompletion(t *testing.T) {
	ctx := context.Background()
	a := NewApp(AppConfig{})
	a.Configure(newAppTestAgent(t, nil), extension.NewRegistry(), nil)
	a.running = true
	a.runDone = make(chan struct{})
	defer close(a.runDone)
	defer a.stopLoop()
	enter := func(text string) { a.state.editor.SetText(text); a.handleKey(ctx, KeyEvent{Key: KeyEnter}) }
	enter("/loop 15m check tickets")
	for pass := 1; pass <= 2; pass++ {
		if !a.state.activeModel || a.state.loop.passes != pass || a.loopTick() != nil {
			t.Fatal("pass not running")
		}
		enter("/loop status")
		timeout := time.After(2 * time.Second)
		for a.state.activeModel {
			select {
			case e := <-a.events:
				a.applyEvent(ctx, e)
			case <-timeout:
				t.Fatal("prompt stalled")
			}
		}
		l := a.state.loop
		if a.loopTick() == nil || l.delay != 15*time.Minute || l.task != "check tickets" {
			t.Fatal("missing schedule")
		}
		if pass == 1 {
			enter("/loop 2m different task")
			if a.state.loop != l {
				t.Fatal("replaced loop")
			}
			a.state.activeCommand = true
			if a.loopTick() != nil {
				t.Fatal("timer enabled while busy")
			}
			a.state.activeCommand = false
			l.timer.Reset(0)
			select {
			case <-a.loopTick():
				a.runLoopPass(ctx)
			case <-timeout:
				t.Fatal("timer stalled")
			}
		}
	}
	enter("/loop stop")
	if a.state.loop != nil || a.loopTick() != nil {
		t.Fatal("still scheduled")
	}
}

func TestLoopValidationAndCancellation(t *testing.T) {
	a := NewApp(AppConfig{})
	for _, args := range []string{"", "0s test", "-1m test", "1ms test", "15m", "1m /exit", "stop", "bad task"} {
		a.loopCommand(context.Background(), args)
		if a.state.loop != nil {
			t.Fatal(args)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a.state.loop = &promptLoop{delay: time.Minute}
	a.state.activeModel = true
	a.state.cancel = cancel
	a.state.editor.SetText("/loop stop")
	a.handleKey(ctx, KeyEvent{Key: KeyEnter})
	if ctx.Err() == nil || a.state.loop != nil {
		t.Fatal("did not cancel")
	}
	a.state.loop = &promptLoop{delay: time.Minute}
	a.finishPrompt(context.Canceled)
	if a.state.loop != nil {
		t.Fatal("rescheduled canceled pass")
	}
	a.state.loop = &promptLoop{timer: time.NewTimer(time.Minute)}
	a.resetConversationState()
	if a.state.loop != nil {
		t.Fatal("carried loop across sessions")
	}
}
