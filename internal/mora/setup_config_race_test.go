//go:build darwin || linux

package mora

import (
	"strings"
	"testing"
	"time"
)

// Setup reads the config before its questions, and the user can change a setting
// in another terminal while a question is open. Finishing setup must save only
// the menu's own answer, the update policy, and keep every other change.
func TestSetupMenuKeepsSettingsChangedWhileOpen(t *testing.T) {
	withTempHome(t)
	withRuntimeGOOS(t, "darwin")
	// huh ignores arrow keys when TERM is "dumb", so do not inherit it.
	t.Setenv("TERM", "xterm-256color")
	run(t, "init")
	run(t, "config", "mcp-write-policy", "tentative")
	run(t, "upgrade", "--policy", "notify")
	cfg := mustConfig(t)

	row := -1
	for i, c := range connectorCatalogForGOOS("darwin") {
		if c.Type == "github" {
			row = i
		}
	}
	if row < 0 {
		t.Fatal("github is missing from the darwin catalog")
	}

	keyboard, terminal := openTestPTY(t)
	var stdout, stderr lockedBuffer
	done := make(chan error, 1)
	go func() { done <- runSetupMenu(testCtx(t), cfg, terminal, &stdout, &stderr) }()

	const down = "\x1b[B"
	for _, step := range []struct {
		prompt, keys string
		before       func()
	}{
		{prompt: "Select connectors to enable", keys: strings.Repeat(down, row) + "x\r"},
		{prompt: "How should Mora keep itself updated?", keys: down + "\r", before: func() { // notify to off
			run(t, "config", "mcp-write-policy", "readonly")
			run(t, "config", "context", "small")
		}},
		{prompt: "Pull data now?", keys: "n"},
	} {
		deadline := time.Now().Add(20 * time.Second)
		for !strings.Contains(stdout.String(), step.prompt) {
			select {
			case err := <-done:
				t.Fatalf("setup stopped before %q: %v\n%s", step.prompt, err, stdout.String())
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("prompt %q never appeared; output:\n%s", step.prompt, stdout.String())
			}
		}
		if step.before != nil {
			step.before()
		}
		if _, err := keyboard.WriteString(step.keys); err != nil {
			t.Fatalf("type into pty: %v", err)
		}
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("setup: %v\n%s", err, stdout.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("setup menu did not finish; output:\n%s", stdout.String())
	}

	got := mustConfig(t)
	if got.MCPWritePolicy != "readonly" {
		t.Errorf("stored write policy = %q, want the readonly set while setup was open", got.MCPWritePolicy)
	}
	if got.ContextProfile != "small" {
		t.Errorf("stored context profile = %q, want the small set while setup was open", got.ContextProfile)
	}
	if got.UpdatePolicy != string(updatePolicyOff) {
		t.Errorf("stored update policy = %q, want the off chosen in the menu", got.UpdatePolicy)
	}
}
