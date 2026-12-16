package mora

import (
	"bytes"
	"errors"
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
