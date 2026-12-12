package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixtureCLI(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "gencask")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", binary, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOSUMDB=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	return binary
}

// AC-001.1: invoke the real CLI, not just the library.
func TestOneInstallFixtureCLI(t *testing.T) {
	cmd := exec.Command(fixtureCLI(t), "--fixture", "--fixture-url", "http://127.0.0.1:18743/positive.zip", "--fixture-sha256", strings.Repeat("a", 64), "--out", "-")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`app "Mora.app"`, `app "Mora Status.app"`, `target: "mora"`, "Synthetic packaging only"} {
		if !bytes.Contains(out, []byte(want)) {
			t.Fatalf("missing %s: %s", want, out)
		}
	}
}

// AC-002.1 AC-002.2 AC-002.3 AC-002.4: rejection precedes output/file I/O.
// The generator has no network client; URLs are parsed without contacting them.
func TestOneInstallInputBoundary(t *testing.T) {
	binary := fixtureCLI(t)
	sha := strings.Repeat("a", 64)
	validURL := "http://127.0.0.1:18743/positive.zip"
	var cases [][]string
	for _, url := range []string{"https://example.com/a.zip", "http://localhost:18743/a.zip", "http://127.0.0.1/a.zip", ":bad", "http://127.0.0.1:18743/a.zip?x=1", "http://user@127.0.0.1:18743/a.zip", "http://127.0.0.1:18743/a.zip#x", "http://127.0.0.1:18743/a%22.zip", "http://127.0.0.1:99999/a.zip"} {
		cases = append(cases, []string{"--fixture", "--fixture-url", url, "--fixture-sha256", sha})
	}
	for _, bad := range []string{"", strings.Repeat("a", 63), strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		cases = append(cases, []string{"--fixture", "--fixture-url", validURL, "--fixture-sha256", bad})
	}
	for _, extra := range [][]string{{"--tag", "v1.2.3"}, {"--checksums", "missing"}, {"--app", "mora"}, {"--auto-updates=false"}, {"--fixture=false"}} {
		args := []string{"--fixture", "--fixture-url", validURL, "--fixture-sha256", sha}
		cases = append(cases, append(args, extra...))
	}
	cases = append(cases, []string{"--fixture-url", validURL, "--fixture-sha256", sha})
	for _, args := range cases {
		dir := t.TempDir()
		output := filepath.Join(dir, "mora.rb")
		for _, dest := range []string{"-", output} {
			cmd := exec.Command(binary, append(append([]string{}, args...), "--out", dest)...)
			cmd.Dir = dir
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err == nil || stdout.Len() != 0 {
				t.Fatalf("%v: err=%v stdout=%s stderr=%s", args, err, stdout.String(), stderr.String())
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("rejected input wrote files: %v %v", entries, err)
			}
		}
	}
}
