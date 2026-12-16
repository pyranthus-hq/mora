package mora

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// finishSetup carries the ordering and the warn-not-abort rule on every
// platform; the darwin pty tests prove that the real menu goes through it.
func TestFinishSetupSchedulesUpdatesLastAndNeverAborts(t *testing.T) {
	connectErr := errors.New("sign-in cancelled")
	for _, tc := range []struct {
		name      string
		policy    updatePolicy
		connect   error
		sched     error
		wantOrder string
	}{
		{"success", updatePolicyAuto, nil, nil, "connectors,schtasks"},
		{"schedule failure only warns", updatePolicyNotify, nil, errors.New("exit status 125"), "connectors,schtasks"},
		{"connector error is returned and the saved policy still gets its job", updatePolicyNotify, connectErr, nil, "connectors,schtasks"},
		{"connector error survives a schedule failure", updatePolicyNotify, connectErr, errors.New("exit status 125"), "connectors,schtasks"},
		{"off installs nothing", updatePolicyOff, nil, nil, "connectors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			withRuntimeGOOS(t, "windows") // one scheduler call per install, and no plist on disk
			var order []string
			withScheduleRunner(t, func(name string, _ ...string) ([]byte, error) {
				order = append(order, name)
				return nil, tc.sched
			})
			var stdout, stderr bytes.Buffer
			err := finishSetup(mustConfig(t), tc.policy, &stdout, &stderr, func() error {
				order = append(order, "connectors")
				return tc.connect
			})
			if !errors.Is(err, tc.connect) {
				t.Errorf("finishSetup error = %v, want %v", err, tc.connect)
			}
			if got := strings.Join(order, ","); got != tc.wantOrder {
				t.Errorf("order = %s, want %s", got, tc.wantOrder)
			}
			warned := strings.Contains(stderr.String(), "mora schedule install update-daily") && strings.Contains(stderr.String(), "exit status 125")
			if warned != (tc.sched != nil) {
				t.Errorf("stderr warning present = %v, want %v:\n%s", warned, tc.sched != nil, stderr.String())
			}
		})
	}
}

func launchctlVerbs(calls []scheduleCall) string {
	verbs := make([]string, 0, len(calls))
	for _, c := range calls {
		verbs = append(verbs, c.args[0])
	}
	return strings.Join(verbs, ",")
}

// An update-daily loaded from an older plist (with RunAtLoad) must be gone, and
// the corrected plist on disk, before the first connector runs: a setup killed
// there must not leave the old job behind.
func TestFinishSetupSuspendsLoadedUpdateDailyBeforeConnectors(t *testing.T) {
	withTempHome(t)
	withRuntimeGOOS(t, "darwin")
	cfg := mustConfig(t)
	plistPath := filepath.Join(cfg.HomeDir(), "Library", "LaunchAgents", "com.mora.update-daily.plist")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<key>RunAtLoad</key><true/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded := true
	calls := withScheduleRunner(t, func(_ string, args ...string) ([]byte, error) {
		switch args[0] {
		case "bootout":
			if !strings.HasSuffix(args[1], "/com.mora.update-daily") {
				t.Errorf("bootout target = %s", args[1])
			}
			if !loaded {
				return nil, errors.New("exit status 3") // launchctl's "not loaded"
			}
			loaded = false
		case "bootstrap":
			loaded = true
		}
		return nil, nil
	})
	ran := false
	var stdout, stderr bytes.Buffer
	err := finishSetup(cfg, updatePolicyAuto, &stdout, &stderr, func() error {
		ran = true
		if loaded {
			t.Error("the old update-daily is still loaded while connectors run")
		}
		if got := launchctlVerbs(*calls); got != "bootout" {
			t.Errorf("launchctl calls before connectors = %q, want only bootout", got)
		}
		plist, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(plist), "RunAtLoad") || !strings.Contains(string(plist), "<string>com.mora.update-daily</string>") {
			t.Errorf("plist before connectors is not the corrected one:\n%s", plist)
		}
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("finishSetup: ran=%v err=%v", ran, err)
	}
	if !loaded {
		t.Error("update-daily was not loaded again after connectors")
	}
	if stderr.Len() != 0 {
		t.Errorf("unexpected warning: %s", stderr.String())
	}
}

// The old update-daily may still be running after an unexplained bootout
// failure, so no connector may run and no install may hide it. "Not loaded" and
// "no GUI domain" both prove that nothing is loaded, so setup goes on.
func TestFinishSetupStopsWhenUpdateDailyCannotBeUnloaded(t *testing.T) {
	for _, tc := range []struct {
		name, out, status string
		stops             bool
	}{
		{"job not loaded", "Boot-out failed: 3: No such process", "exit status 3", false},
		{"service not found", "Boot-out failed: 113: Could not find specified service", "exit status 113", false},
		{"no GUI domain", "Could not find domain for user gui: 501", "exit status 112", false},
		{"GUI domain unsupported", "Boot-out failed: 125: Domain does not support specified action", "exit status 125", false},
		{"I/O error", "Boot-out failed: 5: Input/output error", "exit status 5", true},
		{"job still stopping", "Boot-out failed: 36: Operation now in progress", "exit status 36", true},
		{"launchctl did not run", "", "fork/exec /bin/launchctl: resource temporarily unavailable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			withRuntimeGOOS(t, "darwin")
			bootoutErr := errors.New(tc.status)
			calls := withScheduleRunner(t, func(_ string, args ...string) ([]byte, error) {
				if args[0] == "bootout" {
					return []byte(tc.out), bootoutErr
				}
				return nil, nil
			})
			ran := false
			var stdout, stderr bytes.Buffer
			err := finishSetup(mustConfig(t), updatePolicyAuto, &stdout, &stderr, func() error {
				ran = true
				return nil
			})
			if ran == tc.stops {
				t.Errorf("connectors ran = %v, want %v", ran, !tc.stops)
			}
			if !tc.stops {
				if err != nil {
					t.Errorf("finishSetup: %v", err)
				}
				return
			}
			if !errors.Is(err, bootoutErr) || !strings.Contains(err.Error(), tc.out) || !strings.Contains(err.Error(), "update-daily") {
				t.Errorf("error does not report the failed unload: %v", err)
			}
			if got := launchctlVerbs(*calls); got != "bootout" {
				t.Errorf("launchctl calls = %s, want only the failed bootout", got)
			}
		})
	}
}

// A plist that cannot be corrected would bring the old job back at the next
// login, so it stops setup too.
func TestFinishSetupStopsWhenUpdateDailyPlistCannotBeWritten(t *testing.T) {
	withTempHome(t)
	withRuntimeGOOS(t, "darwin")
	cfg := mustConfig(t)
	if err := os.WriteFile(filepath.Join(cfg.HomeDir(), "Library"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	calls := withScheduleRunner(t, nil)
	var stdout, stderr bytes.Buffer
	err := finishSetup(cfg, updatePolicyAuto, &stdout, &stderr, func() error {
		t.Error("connectors ran")
		return nil
	})
	if err == nil {
		t.Error("finishSetup hid the failed plist write")
	}
	if got := launchctlVerbs(*calls); got != "bootout" {
		t.Errorf("launchctl calls = %s, want the loaded copy booted out anyway", got)
	}
}
