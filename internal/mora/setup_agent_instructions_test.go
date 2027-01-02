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
	for _, key := range rulesAgentEnv {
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
		command := func(action, answer string) string {
			t.Helper()
			var out bytes.Buffer
			if err := cmdSetup(testCtx(t), []string{"agent-instructions", action, name}, &out, &out, strings.NewReader(answer)); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		command("install", "no\n")
		command("install", "yes") // EOF without a submitted line.
		check(original)
		command("install", "yes\n")
		installed := append(append(bytes.Clone(original), '\n', '\n'), setupInstructionsBlock()...)
		check(installed)
		command("install", "yes\n")
		check(installed)
		command("remove", "no\n")
		check(installed)
		edited := bytes.Replace(installed, []byte("text version 2"), []byte("previous text version"), 1)
		if err := os.WriteFile(name, edited, 0o600); err != nil {
			t.Fatal(err)
		}
		if out := command("install", "yes\nno\n"); !strings.Contains(out, "previous text version") || !strings.Contains(out, "Continue?") {
			t.Fatalf("edited block not shown for renewed consent: %q", out)
		}
		check(edited)
		command("install", "yes\nyes\n")
		check(installed)
		if err := os.WriteFile(name, edited, 0o600); err != nil {
			t.Fatal(err)
		}
		command("remove", "yes\nno\n")
		check(edited)
		command("remove", "yes\nyes\n")
		command("remove", "yes\n")
		check(original)
	}
}

func TestSetupAgentInstructionsNewFileAndAmbiguousMarkers(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "AGENTS.md")
	if _, err := updateSetupInstructions(path, true, nil); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(got, []byte(setupInstructionsBegin+"\n")) ||
		!bytes.Contains(got, []byte("(text version 2)")) || bytes.Contains(got, []byte("text version 2 draft")) {
		t.Fatalf("new instruction file has wrong header: %q, %v", got, err)
	}
	for _, text := range []string{setupInstructionsBegin, setupInstructionsEnd + "\n" + setupInstructionsBegin,
		setupInstructionsBegin + "\n" + setupInstructionsBegin + "\n" + setupInstructionsEnd} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := updateSetupInstructions(path, false, func([]byte) bool { return true }); err == nil {
			t.Fatal("ambiguous markers accepted")
		}
	}
	link := filepath.Join(dir, "CLAUDE.md")
	if err := os.Symlink(path, link); err == nil {
		if _, err := updateSetupInstructions(link, true, nil); err == nil {
			t.Fatal("symlink accepted")
		}
	}
}
