package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trobrock/notch/internal/extension"
	"github.com/trobrock/notch/internal/model"
	"github.com/trobrock/notch/internal/session"
	"github.com/trobrock/notch/internal/tools"
)

func TestReadImageReachesModelAndPersists(t *testing.T) {
	dir := t.TempDir()
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 4, 7))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "picture.png"), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	want := model.Image{MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString(picture.Bytes())}
	store, err := session.New(t.TempDir(), dir, "fake", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	reg := extension.NewRegistry()
	if err := reg.RegisterTool(tools.NewRead(dir)); err != nil {
		t.Fatal(err)
	}
	check := func(messages []model.Message) {
		t.Helper()
		for _, message := range messages {
			for _, block := range message.Content {
				if block.Type == "tool_result" && block.ToolUseID == "read-1" {
					if block.Image == nil || *block.Image != want || block.IsError {
						t.Fatalf("unexpected tool result: %+v", block)
					}
					return
				}
			}
		}
		t.Fatal("missing read result")
	}
	calls := 0
	provider := providerFunc(func(_ context.Context, req model.Request, _ func(model.StreamEvent)) (model.Response, error) {
		calls++
		if calls == 1 {
			return model.Response{StopReason: "tool_use", Content: []model.Block{{
				Type: "tool_use", ID: "read-1", Name: "read", Arguments: json.RawMessage(`{"path":"picture.png"}`),
			}}}, nil
		}
		check(req.Messages)
		return model.Response{StopReason: "end_turn"}, nil
	})
	a, err := New(Config{Provider: provider, Registry: reg, Session: store, Model: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Prompt(context.Background(), "read picture.png", func(event Event) {
		if event.Type == "tool_end" {
			body, err := json.Marshal(event)
			if err != nil || strings.Contains(string(body), want.Data) {
				t.Errorf("unexpected tool event output: %s, %v", body, err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("provider calls = %d, want 2", calls)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	loaded, err := session.Load(store.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer loaded.Close()
	check(loaded.Messages)
}
