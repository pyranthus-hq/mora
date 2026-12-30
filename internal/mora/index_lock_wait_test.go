package mora

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	indexstore "github.com/pyranthus-hq/mora/internal/index"
)

const (
	lockWaitRole = "MORA_LOCKWAIT_ROLE"
	lockWaitHeld = "MORA_LOCKWAIT_HELD" // file: the slow rebuild holds the writer lock
	lockWaitGo   = "MORA_LOCKWAIT_GO"   // file: the slow rebuild may go on
)

// TestWritersAndRebuildsOutwaitALongRebuild runs separate processes against one
// index. The first rebuild holds the writer lock for longer than every wait limit,
// as a real rebuild of a large vault does; the limits are shortened so the test
// stays fast. TestNoUserVisibleSQLITEBUSY cannot see this fault: its vault has a
// few notes, so its rebuild ends long before the 15 second limit.
func TestWritersAndRebuildsOutwaitALongRebuild(t *testing.T) {
	if role := os.Getenv(lockWaitRole); role != "" {
		lockWaitChild(t, role)
		return
	}
	// Children inherit this environment, so it must name the sandbox by itself.
	withTempHomeSetenv(t)
	t.Setenv("MORA_CONFIG_DIR", filepath.Join(os.Getenv("HOME"), ".config", "mora"))
	t.Setenv("MORA_EMBEDDER", "")
	run(t, "init")
	cfg := mustConfig(t)
	gate2Write(t, cfg, coreBIdxmem("", "global", "insight", "Seed", "seedbody"))
	if _, err := rebuildIndex(testCtx(t), cfg); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	held, goOn := filepath.Join(dir, "held"), filepath.Join(dir, "go")

	type child struct {
		role string
		cmd  *exec.Cmd
		out  bytes.Buffer
		done chan error
	}
	start := func(role string) *child {
		c := &child{role: role, done: make(chan error, 1)}
		c.cmd = exec.Command(os.Args[0], "-test.run=^TestWritersAndRebuildsOutwaitALongRebuild$", "-test.count=1")
		c.cmd.Env = append(os.Environ(), lockWaitRole+"="+role, lockWaitHeld+"="+held, lockWaitGo+"="+goOn)
		c.cmd.Stdout, c.cmd.Stderr = &c.out, &c.out
		if err := c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.cmd.Process.Kill() })
		go func() { c.done <- c.cmd.Wait() }()
		return c
	}

	holder := start("holder")
	waitForLockWaitFile(t, held)
	others := []*child{start("rebuild"), start("refresh"), start("write-cli"), start("write-mcp")}
	// Every wait limit of the others is far below this hold.
	time.Sleep(1500 * time.Millisecond)
	if err := os.WriteFile(goOn, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range append([]*child{holder}, others...) {
		select {
		case err := <-c.done:
			if err != nil || containsBusy(c.out.String()) {
				t.Errorf("%s: %v\n%s", c.role, err, c.out.String())
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("%s never ended", c.role)
		}
	}
	if t.Failed() {
		return
	}
	for _, want := range []string{"clinotebody", "mcpnotebody"} {
		got, err := searchMemories(testCtx(t), cfg, want, "", 5)
		if err != nil || len(got) != 1 {
			t.Errorf("search %q after the storm: %d results, %v", want, len(got), err)
		}
	}
}

func lockWaitChild(t *testing.T, role string) {
	indexstore.WriterBusyTimeout = 100 * time.Millisecond
	indexUpsertBusyDeadline = 200 * time.Millisecond
	cfg := mustConfig(t)
	ctx := context.Background()
	found := func(word string) {
		got, err := searchMemories(ctx, cfg, word, "", 5)
		if err != nil || len(got) != 1 {
			t.Errorf("a new note was not found right after its write: %d results, %v", len(got), err)
		}
	}
	var err error
	switch role {
	case "holder":
		orig := listRebuildFiles
		listRebuildFiles = func(c Config) ([]string, error) { // runs inside the write transaction
			if werr := os.WriteFile(os.Getenv(lockWaitHeld), nil, 0o600); werr != nil {
				return nil, werr
			}
			waitForLockWaitFile(t, os.Getenv(lockWaitGo))
			return orig(c)
		}
		_, err = rebuildIndex(ctx, cfg)
	case "rebuild":
		_, err = rebuildIndex(ctx, cfg)
	case "refresh":
		_, err = refreshIndex(ctx, cfg)
	case "write-cli":
		var out bytes.Buffer
		err = Run(ctx, []string{"write", "--title", "Cli note", "clinotebody"}, &out, &out, strings.NewReader(""))
		if containsBusy(out.String()) {
			t.Errorf("cli output: %s", out.String())
		}
		found("clinotebody")
	case "write-mcp":
		var res any
		res, err = callMCPTool(ctx, "write_memory", map[string]any{"title": "Mcp note", "text": "mcpnotebody"})
		if out := fmt.Sprint(res); containsBusy(out) || strings.Contains(out, "index_stale") {
			t.Errorf("mcp answer: %s", out)
		}
		found("mcpnotebody")
		waitForAuthoredReconciles(30 * time.Second)
	}
	if err != nil {
		t.Errorf("%s: %v", role, err)
	}
}

func waitForLockWaitFile(t *testing.T, path string) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", filepath.Base(path))
		}
	}
}
