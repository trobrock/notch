package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/trobrock/notch/internal/extension"
)

func execute(t *testing.T, tool extension.Tool, args any) (extension.ToolResult, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return tool.Execute(context.Background(), raw, nil)
}

func TestRegisterBuiltins(t *testing.T) {
	reg := extension.NewRegistry()
	if err := RegisterBuiltins(reg, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range reg.Tools() {
		names = append(names, tool.Definition.Name)
		if tool.Source != builtinSource {
			t.Errorf("tool %q source = %q", tool.Definition.Name, tool.Source)
		}
	}
	want := []string{"bash", "edit", "find", "grep", "ls", "read", "read_tool_result", "write"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("registered names = %v, want %v", names, want)
	}
	if err := RegisterBuiltins(reg, t.TempDir()); err == nil {
		t.Fatal("second registration unexpectedly succeeded")
	}
	if err := RegisterBuiltins(nil, ""); err == nil {
		t.Fatal("nil registry unexpectedly succeeded")
	}
}

func TestReadWriteAndEdit(t *testing.T) {
	dir := t.TempDir()
	write := NewWrite(dir)
	if _, err := execute(t, write, map[string]any{
		"path": "nested/file.txt", "content": "one\ntwo\nthree\nfour\n",
	}); err != nil {
		t.Fatal(err)
	}

	read := NewRead(dir)
	result, err := execute(t, read, map[string]any{"path": "nested/file.txt", "offset": 2, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	if result.Content != "two\nthree\n\n[Read truncated: showing lines 2-3. If more is needed, continue with offset=4 for the same file.]" {
		t.Fatalf("read content = %q", result.Content)
	}

	edit := NewEdit(dir)
	if _, err := execute(t, edit, map[string]any{
		"path": "nested/file.txt", "old_text": "two\nthree", "new_text": "2\n3",
	}); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "nested", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "one\n2\n3\nfour\n" {
		t.Fatalf("edited content = %q", content)
	}

	if _, err := execute(t, edit, map[string]any{
		"path": "nested/file.txt", "old_text": "\n", "new_text": "!",
	}); err == nil || !strings.Contains(err.Error(), "must be unique") {
		t.Fatalf("non-unique edit error = %v", err)
	}
}

func TestReadCapsOutputAndAllowsParentPath(t *testing.T) {
	parent := t.TempDir()
	base := filepath.Join(parent, "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("x", OutputLimit+100)
	if err := os.WriteFile(filepath.Join(parent, "outside.txt"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := execute(t, NewRead(base), map[string]any{"path": "../outside.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Content) > OutputLimit || !strings.Contains(result.Content, "truncated within line 1") {
		t.Fatalf("output length = %d, want bounded output with partial-line notice", len(result.Content))
	}
	if _, ok := result.Details["next_offset"]; ok {
		t.Fatal("oversized line must not offer a continuation that skips its remainder")
	}
	if truncated, _ := result.Details["truncated"].(bool); !truncated {
		t.Fatalf("details = %#v, want truncated", result.Details)
	}
}

func TestSearchAndListTools(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"a.go":        "package sample\n// needle\n",
		"b.txt":       "needle ignored by glob\n",
		"sub/c.go":    "package sample\nvar needle = true\n",
		"sub/skip.md": "nothing\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	grepResult, err := execute(t, NewGrep(dir), map[string]any{
		"pattern": `\bneedle\b`, "path": ".", "glob": "*.go",
	})
	if err != nil {
		t.Fatal(err)
	}
	grepLines := strings.Split(grepResult.Content, "\n")
	if len(grepLines) != 2 || !strings.HasPrefix(grepLines[0], "a.go:2:") || !strings.HasPrefix(grepLines[1], filepath.Join("sub", "c.go")+":2:") {
		t.Fatalf("grep output = %q", grepResult.Content)
	}

	findResult, err := execute(t, NewFind(dir), map[string]any{"path": ".", "pattern": "*.go"})
	if err != nil {
		t.Fatal(err)
	}
	found := strings.Split(findResult.Content, "\n")
	sort.Strings(found)
	wantFound := []string{"a.go", filepath.Join("sub", "c.go")}
	if !reflect.DeepEqual(found, wantFound) {
		t.Fatalf("find output = %v, want %v", found, wantFound)
	}

	lsResult, err := execute(t, NewLS(dir), map[string]any{"path": "sub"})
	if err != nil {
		t.Fatal(err)
	}
	if lsResult.Content != "c.go\nskip.md" {
		t.Fatalf("ls output = %q", lsResult.Content)
	}
}

func TestBashExitAndCancellation(t *testing.T) {
	tool := NewBash(t.TempDir())
	// printf and exit are shell language built-ins, so this test does not depend
	// on optional external commands being installed.
	result, err := execute(t, tool, map[string]any{"command": "printf output; exit 7"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || result.Content != "output" || result.Details["exit_code"] != 7 {
		t.Fatalf("bash result = %#v", result)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	raw := json.RawMessage(`{"command":"printf unreachable"}`)
	_, err = tool.Execute(ctx, raw, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled bash error = %v", err)
	}
}

func TestReadContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, text          string
		offset, limit, next int
		prefix, remainder   string
	}{
		{"line-limit", "one\ntwo\nthree\nfour\n", 2, 2, 4, "two\nthree", "four"},
		{"empty-lines", "\n\nx\n", 1, 2, 3, "\n", "x"},
		{"trailing-empty-line", "a\n\nb\n", 1, 2, 3, "a\n", "b"},
		{"byte-limit", strings.Repeat("x", OutputLimit-300) + "\ntail line that exceeds the remaining budget by quite a bit\nlast\n", 1, 100, 2, strings.Repeat("x", OutputLimit-300), "tail line that exceeds the remaining budget by quite a bit\nlast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "file"), []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			tool := NewRead(dir)
			result, err := execute(t, tool, map[string]any{"path": "file", "offset": tc.offset, "limit": tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Content) > OutputLimit || !strings.HasPrefix(result.Content, tc.prefix+"\n\n[Read truncated:") {
				t.Fatalf("unexpected bounded content: len=%d", len(result.Content))
			}
			if result.Details["next_offset"] != tc.next || result.Details["start_line"] != tc.offset || result.Details["end_line"] != tc.next-1 {
				t.Fatalf("details=%#v", result.Details)
			}
			next, err := execute(t, tool, map[string]any{"path": "file", "offset": tc.next})
			if err != nil {
				t.Fatal(err)
			}
			if next.Content != tc.remainder || len(next.Details) != 0 {
				t.Fatalf("continuation=%#v", next)
			}
		})
	}
}

func TestReadCompleteAndEmptyRangesUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name, text    string
		offset, limit int
		want          string
	}{
		{"empty", "", 1, 1, ""},
		{"exact-limit", "a\nb\n", 1, 2, "a\nb"},
		{"unterminated", "a\nb", 1, 2, "a\nb"},
		{"past-eof", "a\n", 5, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "file"), []byte(tc.text), 0600); err != nil {
				t.Fatal(err)
			}
			r, err := execute(t, NewRead(dir), map[string]any{"path": "file", "offset": tc.offset, "limit": tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			if r.Content != tc.want || len(r.Details) != 0 {
				t.Fatalf("result=%#v", r)
			}
		})
	}
}

func TestReadOversizedUnicodeLine(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(strings.Repeat("界", OutputLimit)+"\nnext"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := execute(t, NewRead(dir), map[string]any{"path": "file"})
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.ValidString(r.Content) || len(r.Content) > OutputLimit || r.Details["partial_line"] != 1 {
		t.Fatalf("invalid partial-line result: %#v", r.Details)
	}
	if _, ok := r.Details["next_offset"]; ok {
		t.Fatal("partial line must not skip data")
	}
}

func TestReadScannerLimitStillErrors(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(strings.Repeat("x", maxLineBytes+1)), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := execute(t, NewRead(dir), map[string]any{"path": "file"})
	if err == nil || !strings.Contains(err.Error(), "token too long") {
		t.Fatalf("error = %v", err)
	}
}

func TestReadDefaultPageAndExplicitLimit(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("line\n", 250)
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := execute(t, NewRead(dir), map[string]any{"path": "file"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(result.Content, "line\n") != 100 || !strings.Contains(result.Content, "offset=101") {
		t.Fatalf("default page: %q", result.Content)
	}
	next, err := execute(t, NewRead(dir), map[string]any{"path": "file", "offset": 101, "limit": 150})
	if err != nil || next.Content != strings.TrimSuffix(strings.Repeat("line\n", 150), "\n") {
		t.Fatalf("continuation: %#v, %v", next, err)
	}
	full, err := execute(t, NewRead(dir), map[string]any{"path": "file", "limit": 250})
	if err != nil || full.Content != strings.TrimSuffix(content, "\n") {
		t.Fatalf("explicit limit: %#v, %v", full, err)
	}
}

func TestGrepSkipsBinaryAndNestedGitWithOverrides(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"source.txt": "needle café\n", "image.png": "needle\x00binary\n", ".git/index": "needle\n", "nested/.git/config": "needle\n", "empty": "",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name   string
		args   map[string]any
		want   []string
		absent []string
	}{
		{"defaults", map[string]any{"pattern": "needle"}, []string{"source.txt:1:needle café"}, []string{"image.png", ".git"}},
		{"binary", map[string]any{"pattern": "needle", "includeBinary": true}, []string{"image.png", "source.txt"}, []string{".git"}},
		{"git", map[string]any{"pattern": "needle", "includeGit": true}, []string{".git/index", "nested/.git/config"}, []string{"image.png"}},
		{"explicit git root", map[string]any{"pattern": "needle", "path": ".git"}, []string{".git/index"}, nil},
		{"explicit binary remains skipped", map[string]any{"pattern": "needle", "path": "image.png"}, nil, []string{"needle"}},
		{"explicit binary override", map[string]any{"pattern": "needle", "path": "image.png", "includeBinary": true}, []string{"needle"}, nil},
		{"glob retained", map[string]any{"pattern": "needle", "glob": "*.txt", "includeGit": true, "includeBinary": true}, []string{"source.txt"}, []string{"image.png", ".git"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := execute(t, NewGrep(dir), tt.args)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(result.Content, want) {
					t.Errorf("missing %q in %q", want, result.Content)
				}
			}
			for _, absent := range tt.absent {
				if strings.Contains(result.Content, absent) {
					t.Errorf("unexpected %q in %q", absent, result.Content)
				}
			}
		})
	}
}

func TestGrepBoundsMatchesAndPointsToSource(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(strings.Repeat("needle\n", 50)+"needle last\ncontext\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := NewGrep(dir)
	result, err := execute(t, tool, map[string]any{"pattern": "needle"})
	if err != nil || result.Details["truncated"] != true || !strings.Contains(result.Content, "file.txt:50:needle") || strings.Contains(result.Content, "needle last") || !strings.Contains(result.Content, "raise limit") {
		t.Fatalf("default grep: %#v, %v", result, err)
	}
	for _, args := range []map[string]any{
		{"pattern": "needle", "limit": 51},
		{"pattern": "needle last", "path": "file.txt", "limit": 1},
	} {
		result, err = execute(t, tool, args)
		if err != nil || result.Details["truncated"] == true || !strings.Contains(result.Content, "file.txt:51:needle last") {
			t.Fatalf("override grep: %#v, %v", result, err)
		}
	}
	result, err = execute(t, NewRead(dir), map[string]any{"path": "file.txt", "offset": 51, "limit": 2})
	if err != nil || result.Content != "needle last\ncontext" {
		t.Fatalf("source: %#v, %v", result, err)
	}
	if _, err := execute(t, tool, map[string]any{"pattern": "needle", "limit": 0}); err == nil {
		t.Fatal("expected zero limit to be rejected")
	}
}

func TestGrepLabelsByteTruncation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(strings.Repeat("界", OutputLimit)+"\nneedle\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := execute(t, NewGrep(dir), map[string]any{"pattern": "界|needle", "limit": 1000})
	if err != nil || result.Details["truncated"] != true || len(result.Content) > OutputLimit || !utf8.ValidString(result.Content) || !strings.Contains(result.Content, "Grep truncated at the output byte limit") {
		t.Fatalf("large grep line: %d bytes, %v", len(result.Content), err)
	}
}

func TestBashLabelsExcerptAndPreservesFailure(t *testing.T) {
	dir := t.TempDir()
	const lastLine = "decisive failure"
	log := strings.Repeat("build output\n", OutputLimit) + lastLine + "\n"
	if err := os.WriteFile(filepath.Join(dir, "private.log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := execute(t, NewBash(dir), map[string]any{"command": "cat private.log; exit 7"})
	if err != nil || !result.IsError || result.Details["exit_code"] != 7 || result.Details["truncated"] != true || !strings.Contains(result.Content, "not the full log") || len(result.Content) > OutputLimit || strings.Contains(result.Content, lastLine) {
		t.Fatalf("bash details=%#v, length=%d, err=%v", result.Details, len(result.Content), err)
	}
	result, err = execute(t, NewRead(dir), map[string]any{"path": "private.log", "offset": OutputLimit + 1})
	if err != nil || result.Content != lastLine {
		t.Fatalf("full log source: %#v, %v", result, err)
	}
}
