package mora

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openTestPTY returns the keyboard side and the terminal side of a fresh pty, so
// a test can drive the real interactive menu instead of only its non-TTY exit.
func openTestPTY(t *testing.T) (keyboard, terminal *os.File) {
	t.Helper()
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty: %v", err)
	}
	t.Cleanup(func() { _ = keyboard.Close() })
	fd := int(keyboard.Fd())
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYGRANT, 0); err != nil {
		t.Fatalf("grant pty: %v", err)
	}
	if err := unix.IoctlSetInt(fd, unix.TIOCPTYUNLK, 0); err != nil {
		t.Fatalf("unlock pty: %v", err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatalf("stat pty: %v", err)
	}
	terminal, err = os.OpenFile(fmt.Sprintf("/dev/ttys%03d", unix.Minor(uint64(st.Rdev))), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open pty terminal: %v", err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	return keyboard, terminal
}

// driveSetupMenu runs the real setup menu on a pty: it selects one connector,
// chooses the notify update policy, and answers Yes to "Pull data now?".
// launchctl is always the caller's stub.
func driveSetupMenu(t *testing.T, cfg Config, connector string, stdout, stderr *lockedBuffer) error {
	t.Helper()
	// huh switches to numbered accessible prompts when TERM is "dumb", and those
	// ignore the arrow keys sent below, so do not inherit the parent shell's TERM.
	t.Setenv("TERM", "xterm-256color")
	keyboard, terminal := openTestPTY(t)
	done := make(chan error, 1)
	go func() { done <- runSetupMenu(testCtx(t), cfg, terminal, stdout, stderr) }()

	row := -1
	for i, c := range connectorCatalogForGOOS("darwin") {
		if c.Type == connector {
			row = i
		}
	}
	if row < 0 {
		t.Fatalf("%s is missing from the darwin catalog", connector)
	}
	const down = "\x1b[B" // an arrow, because bubbletea merges a run of "j" runes into one key
	for _, step := range []struct{ prompt, keys string }{
		{"Select connectors to enable", strings.Repeat(down, row) + "x\r"},
		{"How should Mora keep itself updated?", "\r"},
		{"Pull data now?", "y"},
	} {
		deadline := time.Now().Add(20 * time.Second)
		for !strings.Contains(stdout.String(), step.prompt) {
			select {
			case err := <-done:
				return err // the menu stopped early; the caller reports why
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("prompt %q never appeared; output:\n%s", step.prompt, stdout.String())
			}
		}
		if _, err := keyboard.WriteString(step.keys); err != nil {
			t.Fatalf("type into pty: %v", err)
		}
	}
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("setup menu did not finish; output:\n%s", stdout.String())
		return nil
	}
}

func githubEnabled(cfg Config) bool {
	sources, _ := loadSources(cfg)
	for _, s := range sources {
		if s.Type == "github" && s.IsEnabled() {
			return true
		}
	}
	return false
}

// setupMenuConfig is a temp-home config whose stored policy preselects "notify",
// so the menu's policy prompt can be accepted with a bare enter.
func setupMenuConfig(t *testing.T) Config {
	t.Helper()
	withTempHome(t)
	withRuntimeGOOS(t, "darwin")
	run(t, "init")
	cfg := mustConfig(t)
	cfg.UpdatePolicy = string(updatePolicyNotify)
	return cfg
}

// The scheduled update check can replace Mora.app and its index schema, so setup
// must not load it until connectors are enabled and the backfill is done.
func TestSetupMenuInstallsUpdateDailyAfterBackfill(t *testing.T) {
	cfg := setupMenuConfig(t)
	var stdout, stderr lockedBuffer
	var early []string
	calls := withScheduleRunner(t, func(_ string, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" && (!githubEnabled(cfg) || !strings.Contains(stdout.String(), "backfilled ")) {
			early = append(early, strings.Join(args, " "))
		}
		return nil, nil
	})
	if err := driveSetupMenu(t, cfg, "github", &stdout, &stderr); err != nil {
		t.Fatalf("setup: %v\n%s", err, stdout.String())
	}
	if got := launchctlVerbs(*calls); got != "bootout,bootout,bootstrap" {
		t.Fatalf("launchctl calls = %s, want a bootout before connectors, then bootout and bootstrap", got)
	}
	if len(early) != 0 {
		t.Fatalf("update-daily was loaded before connectors and backfill finished: %v", early)
	}
}

// A launchctl failure (for example over SSH with no GUI session) must not cost
// the user the connectors they selected.
func TestSetupMenuSurvivesUpdateDailyInstallFailure(t *testing.T) {
	cfg := setupMenuConfig(t)
	withScheduleRunner(t, func(_ string, args ...string) ([]byte, error) {
		if args[0] == "bootstrap" {
			return []byte("Bootstrap failed: 125: Domain does not support specified action"), errors.New("exit status 125")
		}
		return nil, nil
	})
	var stdout, stderr lockedBuffer
	if err := driveSetupMenu(t, cfg, "github", &stdout, &stderr); err != nil {
		t.Errorf("setup must not fail when only the update schedule fails: %v", err)
	}
	if !githubEnabled(cfg) {
		t.Error("the selected connector was not enabled")
	}
	if got := mustConfig(t).UpdatePolicy; got != string(updatePolicyNotify) {
		t.Errorf("saved update policy = %q, want notify", got)
	}
	for _, want := range []string{"update-daily", "exit status 125", "mora schedule install update-daily"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr warning is missing %q; got:\n%s", want, stderr.String())
		}
	}
}

// Skipping Google leaves setup early, but the update policy is already saved, so
// the job that carries it out must still be installed.
func TestSetupMenuInstallsUpdateDailyWhenOnlyGoogleWasSkipped(t *testing.T) {
	cfg := setupMenuConfig(t)
	t.Setenv("MORA_GOOGLE_CREDENTIALS", "") // force the embedded placeholder
	calls := withScheduleRunner(t, nil)
	var stdout, stderr lockedBuffer
	if err := driveSetupMenu(t, cfg, "gmail", &stdout, &stderr); err != nil {
		t.Fatalf("setup: %v\n%s", err, stdout.String())
	}
	if !strings.Contains(stdout.String(), "Skipping Google for now") {
		t.Fatalf("Google was not skipped; output:\n%s", stdout.String())
	}
	if got := launchctlVerbs(*calls); got != "bootout,bootout,bootstrap" {
		t.Fatalf("launchctl calls = %s, want a bootout before connectors, then bootout and bootstrap", got)
	}
}
