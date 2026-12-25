//go:build !windows

package mora

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// AC-006.1: repair lineage starts at green-main control, never the refused head.
// Base suite health is a separate literal go test ./internal/mora prerequisite;
// ancestry does not claim that the suite passed on this execution host.
func TestHoneRepairBaseLineage(t *testing.T) {
	const base = "5a3bfec97c5d6f6c0c8ba9a0614fdf7b0e21d145"
	const refused = "43bd7ed4fca221319f6ed2a7542e9a58e029cd97"
	history := "\n" + honeCmd(t, "../..", "git", "rev-list", "HEAD") + "\n"
	if strings.Contains(history, "\n"+refused+"\n") {
		t.Fatal("repair must never include the refused head")
	}
	shallow := strings.TrimSpace(honeCmd(t, "../..", "git", "rev-parse", "--is-shallow-repository")) == "true"
	if !shallow && !strings.Contains(history, "\n"+base+"\n") {
		t.Fatal("repair must descend from the clean base without the refused head")
	}
	t.Logf("refused control remains in denominator: %s; no adoption (shallow=%v)", refused, shallow)
}

// AC-006.2 AC-006.3: production registration remains real; child environments
// are explicitly constructed even when inherited host HOME differs.
func TestHoneRepairChildEnvironment(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(root, "scratch")
	if err := os.Mkdir(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "host-home"))
	program, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("Python 3 required:", err)
	}
	cmd, err := honeBoundary(context.Background(), root, program, "-I", "-c", "pass")
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	for _, entry := range cmd.Env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			env[key] = value
		}
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "TMPDIR"} {
		if env[key] != scratch {
			t.Fatalf("%s=%q, want disposable scratch %q", key, env[key], scratch)
		}
	}
	if env["PATH"] != os.Getenv("PATH") {
		t.Fatal("prerequisite toolchain lost")
	}
	TestCLIRegistryMatchesProductionDispatch(t)
	var help strings.Builder
	if err := cmdHone(context.Background(), []string{"--help"}, &help, &help); err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"hone run demo", "hone show ID"} {
		if !strings.Contains(help.String(), route) {
			t.Fatalf("missing production help %s", route)
		}
	}
}
