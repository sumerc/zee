package posttranscribe

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"zee/config"
)

// DefaultCommandTimeout bounds a command whose timeout_s is unset. It is
// longer than the HTTP timeout: a command is often an agent CLI that starts a
// process and signs in on every call.
const DefaultCommandTimeout = 30 * time.Second

// promptVar is replaced, in each argv element, by the profile's prompt.
const promptVar = "{{prompt}}"

// commandPath is the PATH a command is looked up in and runs with: zee's own,
// plus the directories CLIs install to. An app started from Finder gets only
// the system directories, and a script's interpreter (#!/usr/bin/env node) is
// looked up in the same PATH.
func commandPath() string {
	dirs := []string{os.Getenv("PATH"), "/opt/homebrew/bin", "/usr/local/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	dirs = slices.DeleteFunc(dirs, func(d string) bool { return d == "" })
	return strings.Join(dirs, string(os.PathListSeparator))
}

// lookCommand returns the path of program name, searched in commandPath
// unless name is a path itself.
func lookCommand(name string) (string, error) {
	if strings.ContainsAny(name, `/\`) {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(commandPath()) {
		if filepath.IsAbs(dir) {
			if p, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("%q not found in PATH", name)
}

// LookCommand returns the file program name runs from, looked up as a
// command runs: in zee's PATH plus the directories CLIs install to.
func LookCommand(name string) (string, error) { return lookCommand(name) }

// commandNames lists c's commands, sorted.
func commandNames(c config.PostTranscribe) []string { return slices.Sorted(maps.Keys(c.Commands)) }

// command returns the command c runs on, by its model name.
func command(c config.PostTranscribe) (config.Command, error) {
	cmd, ok := c.Commands[Model(c)]
	if !ok || len(cmd.Argv) == 0 {
		return cmd, fmt.Errorf("no command %q in post_transcribe.commands (have: %s)", Model(c), strings.Join(commandNames(c), ", "))
	}
	return cmd, nil
}

// CommandMissing reports whether c runs on a command that cannot start here:
// it is not in post_transcribe.commands, or its program is not found.
func CommandMissing(c config.PostTranscribe) bool {
	if Provider(c) != ProviderCommand {
		return false
	}
	cmd, err := command(c)
	if err == nil {
		_, err = lookCommand(cmd.Argv[0])
	}
	return err != nil
}

// maxCommandOutput bounds what a command may write on stdout or stderr. A
// rewrite is about as long as the dictation, so more is a runaway program.
const maxCommandOutput = 1 << 20

// capped keeps the first max bytes written to it. When more arrive it drops
// them and calls over, once.
type capped struct {
	buf  bytes.Buffer
	max  int
	over func()
	hit  bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); len(p) > room {
		c.buf.Write(p[:room])
		if !c.hit {
			c.hit = true
			c.over()
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

// completeCommand runs command name with system as its prompt and the
// transcript on stdin, and returns its cleaned stdout. No shell runs: the
// transcript never reaches argv.
func completeCommand(name string, cmd config.Command, system, text string) (string, error) {
	argv := slices.Clone(cmd.Argv)
	for i := range argv {
		argv[i] = strings.ReplaceAll(argv[i], promptVar, system)
	}
	path, err := lookCommand(argv[0])
	if err != nil {
		return "", fmt.Errorf("command %q: %w", name, err)
	}
	limit := cmp.Or(time.Duration(cmd.TimeoutS)*time.Second, DefaultCommandTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()

	x := exec.CommandContext(ctx, path, argv[1:]...)
	// Not zee's working directory: a CLI started in a project reads its
	// files (an agent loads the project's CLAUDE.md or AGENTS.md).
	x.Dir = os.TempDir()
	x.Env = append(os.Environ(), "PATH="+commandPath())
	x.Stdin = strings.NewReader(userMessage(text))
	// Both streams are bounded, so a runaway program cannot fill zee's
	// memory: past the limit on stdout the command is stopped.
	stdout := &capped{max: maxCommandOutput, over: cancel}
	stderr := &capped{max: maxCommandOutput, over: func() {}}
	x.Stdout, x.Stderr = stdout, stderr
	// A child the command started can hold stdout open after it is killed;
	// stop waiting for it.
	x.WaitDelay = time.Second
	err = x.Run()
	out := stdout.buf.Bytes()
	if stdout.hit {
		return "", fmt.Errorf("command %q wrote more than %d KiB, stopped", name, maxCommandOutput>>10)
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("command %q timed out after %s", name, limit)
	}
	if err != nil {
		// Some CLIs print their error on stdout (claude -p does).
		msg := []rune(cmp.Or(strings.TrimSpace(stderr.buf.String()), strings.TrimSpace(string(out))))
		if len(msg) > maxErrBody {
			msg = append(msg[:maxErrBody], '…')
		}
		return "", fmt.Errorf("command %q: %v: %s", name, err, string(msg))
	}
	return cleanReply("command "+name, string(out))
}
