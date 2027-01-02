package shell

import (
	"errors"
	"io"
	"strings"
	"testing"
)

type stubShellCmd struct {
	name string
	fn   func(args []string) error
}

func (s *stubShellCmd) Name() string           { return s.name }
func (s *stubShellCmd) Help() string           { return "stub" }
func (s *stubShellCmd) HasTag(CommandTag) bool { return false }
func (s *stubShellCmd) Do(args []string, _ *CommandEnv, _ io.Writer) error {
	return s.fn(args)
}

func TestRunScript(t *testing.T) {
	var seen []string
	stub := &stubShellCmd{
		name: "test.echo",
		fn: func(args []string) error {
			if len(args) > 0 && args[0] == "fail" {
				return errors.New("boom")
			}
			seen = append(seen, strings.Join(args, " "))
			return nil
		},
	}
	orig := Commands
	Commands = append([]command{stub}, Commands...)
	t.Cleanup(func() { Commands = orig })

	if err := runScript("# comment\n\ntest.echo one; test.echo two\nexit\ntest.echo skipped", &CommandEnv{}); err != nil {
		t.Fatalf("runScript valid script failed: %v", err)
	}
	if len(seen) != 2 || seen[0] != "one" || seen[1] != "two" {
		t.Fatalf("seen = %v, want [one two]", seen)
	}

	if err := runScript("test.echo fail", &CommandEnv{}); err == nil {
		t.Fatal("runScript expected error on failing command, got nil")
	}
	if err := runScript("no.such.command", &CommandEnv{}); err == nil {
		t.Fatal("runScript expected error on unknown command, got nil")
	}
}
