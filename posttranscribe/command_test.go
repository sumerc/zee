package posttranscribe

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"zee/config"
)

// commandConfig is the clean profile on command "x" with argv.
func commandConfig(t *testing.T, argv []string, timeoutS int) config.PostTranscribe {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	c := defaults("clean")
	c.Provider, c.Model = ProviderCommand, "x"
	c.Commands = map[string]config.Command{"x": {Argv: argv, TimeoutS: timeoutS}}
	return c
}

// TestRewriteCommand: the transcript reaches the command on stdin (the third
// line of the user message), its stdout is the rewrite, and {{prompt}} in
// argv is the rendered profile prompt.
func TestRewriteCommand(t *testing.T) {
	c := commandConfig(t, []string{"sh", "-c", "sed -n 3p"}, 0)
	if got, err := Rewrite(c, "", "en", "hello; rm -rf ~"); err != nil || got != "hello; rm -rf ~" {
		t.Fatalf("Rewrite = %q, %v; want the transcript back", got, err)
	}

	c = commandConfig(t, []string{"sh", "-c", `printf %s "$1"`, "sh", "{{prompt}}"}, 0)
	got, err := Rewrite(c, "Kubernetes", "en", "x")
	if err != nil || !strings.HasPrefix(got, "You clean up") || !strings.Contains(got, "Kubernetes") {
		t.Fatalf("Rewrite = %q, %v; want the rendered clean prompt", got, err)
	}
}

// TestRewriteCommandFails: a timeout, a failing exit and empty output are
// errors, so the raw transcript is pasted.
func TestRewriteCommandFails(t *testing.T) {
	start := time.Now()
	c := commandConfig(t, []string{"sleep", "10"}, 1)
	if _, err := Rewrite(c, "", "en", "x"); err == nil || !strings.Contains(err.Error(), "timed out after 1s") {
		t.Errorf("err = %v, want timed out after 1s", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("timeout took %s", d)
	}

	c = commandConfig(t, []string{"sh", "-c", "echo boom >&2; exit 3"}, 0)
	if _, err := Rewrite(c, "", "en", "x"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("err = %v, want stderr in it", err)
	}

	c = commandConfig(t, []string{"sh", "-c", "echo login expired; exit 1"}, 0)
	if _, err := Rewrite(c, "", "en", "x"); err == nil || !strings.Contains(err.Error(), "login expired") {
		t.Errorf("err = %v, want stdout in it when stderr is empty", err)
	}

	c = commandConfig(t, []string{"true"}, 0)
	if _, err := Rewrite(c, "", "en", "x"); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("err = %v, want empty text", err)
	}
}

// TestCommandChoices: each command is offered under Command, and one whose
// program is not found, or that is not in commands, is missing.
func TestCommandChoices(t *testing.T) {
	c := commandConfig(t, []string{"sh"}, 0)
	c.Commands["gone"] = config.Command{Argv: []string{"zee-no-such-program"}}
	n := 0
	for _, ch := range Choices(c) {
		if ch.Provider == ProviderCommand {
			n++
			if ch.Group != "Command" {
				t.Errorf("%s in group %q", ch.Model, ch.Group)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d commands offered, want 2", n)
	}
	if CommandMissing(c) || KeyMissing(ProviderCommand) {
		t.Error("sh is missing")
	}
	c.Model = "gone"
	if !CommandMissing(c) {
		t.Error("zee-no-such-program is not missing")
	}
	c.Model = "unknown"
	if !CommandMissing(c) {
		t.Error("a command not in commands is not missing")
	}
}
