package monitor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestGithubMonitorBuildsSafeArgv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("helper script uses sh")
	}
	dir := t.TempDir()
	output := filepath.Join(dir, "args")
	script := filepath.Join(dir, "gh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$GH_ARGS\"\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_ARGS", output)
	r, _ := setup(t)
	tool, _ := r.Tool("monitor_github_pr_checks")
	result, err := tool.Execute(context.Background(), []byte(`{"pr":"42","repo":"owner/repo","requiredOnly":true,"failFast":true,"intervalSeconds":15}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Details["id"] != "mon-1" || result.Details["kind"] != kindTask || !strings.Contains(result.Content, waitGuidance) {
		t.Fatalf("result=%#v", result)
	}
	waitFor(t, func() bool { _, err := os.Stat(output); return err == nil })
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	want := "pr\nchecks\n42\n--watch\n--interval\n15\n--required\n--fail-fast\n--repo\nowner/repo\n"
	if string(data) != want {
		t.Fatalf("args=%q want=%q", data, want)
	}
}

func TestGithubMonitorValidatesInterval(t *testing.T) {
	r, _ := setup(t)
	tool, _ := r.Tool("monitor_github_pr_checks")
	if _, err := tool.Execute(context.Background(), []byte(`{"intervalSeconds":5}`), nil); err == nil {
		t.Fatal("invalid interval succeeded")
	}
}

func TestGitHubChecksWaitForChecksToAppear(t *testing.T) {
	for _, qualifier := range []string{"", "required "} {
		t.Run("no "+qualifier+"checks", func(t *testing.T) {
			gh := fakeGitHub(t, `
if [ ! -e "$GH_ATTEMPT" ]; then
  : > "$GH_ATTEMPT"
  printf "no %schecks reported on the 'example' branch\n" "$GH_QUALIFIER" >&2
  exit 1
fi
printf 'lint pass\n'
`)
			t.Setenv("GH_ATTEMPT", filepath.Join(t.TempDir(), "attempt"))
			t.Setenv("GH_QUALIFIER", qualifier)
			var output lockedBuffer
			err, reason := runGitHubChecks(context.Background(), ".", gh, nil, time.Millisecond, 2*time.Second, &output)
			if err != nil || reason != "process exited" || !strings.Contains(output.String(), "lint pass") {
				t.Fatalf("err=%v reason=%q output=%q", err, reason, output.String())
			}
		})
	}
}

func TestGitHubChecksNoChecksIsNotAPass(t *testing.T) {
	gh := fakeGitHub(t, `printf "no checks reported on the 'example' branch\n" >&2; exit 1`)
	var output lockedBuffer
	err, reason := runGitHubChecks(context.Background(), ".", gh, nil, time.Millisecond, 10*time.Millisecond, &output)
	if err == nil || !strings.Contains(reason, "check result is unknown") || !strings.Contains(output.String(), "no checks reported") {
		t.Fatalf("err=%v reason=%q output=%q", err, reason, output.String())
	}
}

func TestGitHubChecksDoNotRetryOtherFailures(t *testing.T) {
	gh := fakeGitHub(t, `printf 'lint fail\n'; exit 1`)
	var output lockedBuffer
	err, reason := runGitHubChecks(context.Background(), ".", gh, nil, time.Millisecond, 2*time.Second, &output)
	if err == nil || reason != "process exited" || output.String() != "lint fail\n" {
		t.Fatalf("err=%v reason=%q output=%q", err, reason, output.String())
	}
}

func TestGitHubChecksCanCancelWhileWaiting(t *testing.T) {
	gh := fakeGitHub(t, `printf "no checks reported on the 'example' branch\n" >&2; exit 1`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	var output lockedBuffer
	go func() {
		err, _ := runGitHubChecks(ctx, ".", gh, nil, time.Minute, 2*time.Minute, &output)
		done <- err
	}()
	waitFor(t, func() bool { return strings.Contains(output.String(), "Waiting up to") })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("monitor did not stop after cancellation")
	}
}

func fakeGitHub(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("helper script uses sh")
	}
	name := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(name, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestGitHubMonitorFailureWakesWithScopedRepairGuidance(t *testing.T) {
	gh := fakeGitHub(t, "printf 'required-check failed\\n'; exit 1\n")
	t.Setenv("PATH", filepath.Dir(gh)+string(os.PathListSeparator)+os.Getenv("PATH"))
	r, h := setup(t)
	tool, _ := r.Tool("monitor_github_pr_checks")
	if _, err := tool.Execute(context.Background(), []byte(`{"pr":"42"}`), nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.followups) > 0 })
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.followups) != 1 || !strings.Contains(h.followups[0], "required-check failed") || !strings.Contains(h.followups[0], "check the base revision") || !strings.Contains(h.followups[0], "ask before expanding scope") {
		t.Fatalf("follow-ups: %q", h.followups)
	}
}
