package mora

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetupAgentInstructionsConsentAndBytePreservation(t *testing.T) {
	withTempHome(t)
	t.Chdir(t.TempDir())
	for _, key := range []string{"CLAUDE_CODE", "CLAUDECODE", "CODEX_THREAD_ID", "CODEX_SANDBOX", "CURSOR_AGENT", "GEMINI_CLI", "OPENCODE"} {
		t.Setenv(key, "")
	}
	interactive := rulesInteractive
	t.Cleanup(func() { rulesInteractive = interactive })
	rulesInteractive = func(io.Reader) bool { return true }

	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		original := []byte("\xef\xbb\xbf# Existing instructions\r\nKeep these bytes.")
		if err := os.WriteFile(name, original, 0o600); err != nil {
			t.Fatal(err)
		}
		check := func(want []byte) {
			t.Helper()
			got, err := os.ReadFile(name)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("%s bytes = %q, err = %v; want %q", name, got, err, want)
			}
		}
		command := func(action, answer string) {
			t.Helper()
			var out bytes.Buffer
			if err := cmdSetup(testCtx(t), []string{"agent-instructions", action, name}, &out, &out, strings.NewReader(answer)); err != nil {
				t.Fatal(err)
			}
		}
		command("install", "no\n")
		command("install", "yes") // EOF without a submitted line.
		check(original)
		command("install", "yes\n")
		installed := append(bytes.Clone(original), setupInstructionsBlock()...)
		check(installed)
		command("install", "yes\n")
		check(installed)
		command("remove", "no\n")
		check(installed)
		command("remove", "yes\n")
		command("remove", "yes\n")
		check(original)
	}
}

func TestSetupAgentInstructionsRefusesEditedBlockAndSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	edited := []byte(setupInstructionsBegin + "\nUser edit.\n" + setupInstructionsEnd)
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, install := range []bool{false, true} {
		if _, err := updateSetupInstructions(path, install); err == nil {
			t.Fatal("edited block accepted")
		}
	}
	link := filepath.Join(dir, "CLAUDE.md")
	if err := os.Symlink(path, link); err == nil {
		if _, err := updateSetupInstructions(link, true); err == nil {
			t.Fatal("symlink accepted")
		}
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, edited) {
		t.Fatalf("file changed: %q, %v", got, err)
	}
}
