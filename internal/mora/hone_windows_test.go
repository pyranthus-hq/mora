//go:build windows

package mora

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHoneWindowsFailsClosedWithoutBoundary(t *testing.T) {
	if _, err := honeBoundary(context.Background(), t.TempDir(), "python3"); err == nil {
		t.Fatal("expected unsupported process isolation boundary error on Windows")
	}
	var out, stderr bytes.Buffer
	err := Run(context.Background(), []string{"hone", "show", "missing-win-run", "--state-dir", t.TempDir(), "--json"}, &out, &stderr, strings.NewReader(""))
	code, ok := ExitCodeFor(err)
	if !ok || code != 70 || !json.Valid(out.Bytes()) || !bytes.Contains(out.Bytes(), []byte("UNKNOWN_RUN")) {
		t.Fatalf("unexpected Windows hone show response: err=%v code=%d out=%s", err, code, out.String())
	}
}
