//go:build !windows

package appbundle

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
)

var (
	installerFiles       = []string{"install.sh", "install-app.sh"}
	installerAssignments = regexp.MustCompile(`(?m)^[ \t]*(?:(?:export|readonly)[ \t]+)?VERSION=.*$`)
	installerDefaultLine = regexp.MustCompile(`^VERSION="\$\{VERSION:-([0-9]+\.[0-9]+\.[0-9]+)\}"$`)
)

func readInstallerDefault(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assignments := installerAssignments.FindAllString(string(body), -1)
	if len(assignments) != 1 {
		t.Fatalf("%s has %d VERSION assignments, want one", path, len(assignments))
	}
	match := installerDefaultLine.FindStringSubmatch(assignments[0])
	if match == nil {
		t.Fatalf("%s has no canonical VERSION default line: %q", path, assignments[0])
	}
	return match[1]
}

// AC-001.1
// AC-004.1
// AC-004.2
// AC-004.3
func TestInstallerDefaults(t *testing.T) {
	minimum := semver.New(0, 17, 2, "", "")
	later := t.TempDir()
	for _, name := range installerFiles {
		writeExecutable(t, filepath.Join(later, name), "#   VERSION=0.15.0\n"+`VERSION="${VERSION:-0.18.0}"`+"\n")
	}
	for _, tc := range []struct{ name, dir string }{
		{"repository", "../.."},
		{"later release", later},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var defaults []string
			for _, name := range installerFiles {
				value := readInstallerDefault(t, filepath.Join(tc.dir, name))
				defaults = append(defaults, value)
				version, err := semver.StrictNewVersion(value)
				if err != nil || version.LessThan(minimum) {
					t.Errorf("%s default %s must be at least %s", name, value, minimum)
				}
			}
			if defaults[0] != defaults[1] {
				t.Errorf("installer defaults differ: %s and %s", defaults[0], defaults[1])
			}
		})
	}
}

// AC-001.2
// AC-004.2
// AC-004.4
func TestInstallerRequests(t *testing.T) {
	const defaultRepo = "pyranthus-hq/mora"
	// Keep host gh and curl out of PATH in every run.
	tools := t.TempDir()
	for _, name := range []string{"dirname", "grep", "mkdir", "mktemp", "rm", "tr"} {
		path, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(tools, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, installer := range []struct {
		name, assetPattern, downloadError string
	}{
		{"install.sh", "mora_%s_darwin_arm64.tar.gz", "download failed"},
		{"install-app.sh", "mora_%s_darwin_arm64_app.zip", "app download failed"},
	} {
		t.Run(installer.name, func(t *testing.T) {
			source := filepath.Join("../..", installer.name)
			defaultVersion := readInstallerDefault(t, source)
			script, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				name, version, repo, env string
			}{
				{"unset", defaultVersion, defaultRepo, ""},
				{"empty", defaultVersion, defaultRepo, "VERSION="},
				{"older", "0.12.0", defaultRepo, "VERSION=0.12.0"},
				{"newer", "9.9.9", defaultRepo, "VERSION=9.9.9"},
				{"other repo", defaultVersion, "example/other", "REPO=example/other"},
			} {
				for _, withGH := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/gh=%t", tc.name, withGH), func(t *testing.T) {
						dir := t.TempDir()
						scriptPath := filepath.Join(dir, installer.name)
						writeExecutable(t, scriptPath, string(script))
						stubPath := filepath.Join(dir, "bin")
						if err := os.Mkdir(stubPath, 0o755); err != nil {
							t.Fatal(err)
						}
						writeExecutable(t, filepath.Join(stubPath, "uname"), `#!/bin/sh
case "$1" in
	-s) printf 'Darwin\n' ;;
	-m) printf 'arm64\n' ;;
esac
`)
						for _, name := range []string{"codesign", "spctl", "plutil", "xcrun", "lipo", "ditto", "zipinfo", "unzip"} {
							writeExecutable(t, filepath.Join(stubPath, name), "#!/bin/sh\nexit 1\n")
						}
						writeExecutable(t, filepath.Join(stubPath, "curl"), `#!/bin/sh
for url do :; done
printf 'curl %s\n' "$url" >> "$REQUEST_LOG"
exit 1
`)
						if withGH {
							writeExecutable(t, filepath.Join(stubPath, "gh"), `#!/bin/sh
printf 'gh %s\n' "$*" >> "$REQUEST_LOG"
exit 1
`)
						}
						logPath := filepath.Join(dir, "requests")
						cmd := exec.Command("sh", scriptPath)
						cmd.Dir = dir
						cmd.Env = []string{
							"PATH=" + stubPath + ":" + tools,
							"HOME=" + dir,
							"PREFIX=" + filepath.Join(dir, "prefix"),
							"TMPDIR=" + dir,
							"REQUEST_LOG=" + logPath,
						}
						if tc.env != "" {
							cmd.Env = append(cmd.Env, tc.env)
						}
						output, err := cmd.CombinedOutput()
						if err == nil || !strings.Contains(string(output), installer.downloadError) {
							t.Fatalf("installer did not stop at the stubbed download: %v\n%s", err, output)
						}
						requests, err := os.ReadFile(logPath)
						if err != nil {
							t.Fatal(err)
						}
						lines := strings.Split(string(requests), "\n")
						tag := "v" + tc.version
						asset := fmt.Sprintf(installer.assetPattern, tc.version)
						wantCurl := fmt.Sprintf("curl https://github.com/%s/releases/download/%s/%s", tc.repo, tag, asset)
						if !slices.Contains(lines, wantCurl) {
							t.Errorf("want %q in requests:\n%s", wantCurl, requests)
						}
						wantGH := fmt.Sprintf("gh release download %s --repo %s --pattern %s --dir ", tag, tc.repo, asset)
						if withGH && !slices.ContainsFunc(lines, func(line string) bool { return strings.HasPrefix(line, wantGH) }) {
							t.Errorf("want a request starting with %q in requests:\n%s", wantGH, requests)
						}
					})
				}
			}
		})
	}
}

// AC-002.1
// AC-002.2
// AC-002.3
// AC-002.4
// AC-003.1
// AC-004.2
func TestInstallerDriftScript(t *testing.T) {
	script, err := filepath.Abs("../../scripts/check-installer-drift.sh")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Fatal(err)
	}
	const (
		older     = `VERSION="${VERSION:-0.9.0}"` + "\n"
		equal     = `VERSION="${VERSION:-0.10.0}"` + "\n"
		newer     = `VERSION="${VERSION:-0.10.1}"` + "\n"
		comment   = "#   VERSION=0.15.0\n"
		invalid   = `VERSION="$OTHER"` + "\n"
		staleCLI  = "STALE install.sh: default 0.9.0 is older than newest release tag v0.10.0"
		staleApp  = "STALE install-app.sh: default 0.9.0 is older than newest release tag v0.10.0"
		duplicate = "more than one VERSION assignment"
		noDefault = "no readable VERSION default"
	)
	stableTags := []string{"v0.9.0", "v0.10.0", "v0.10.1-rc.1", "v9.9.9-beta", "mora-status-v9.9.9"}
	for _, tc := range []struct {
		name, cli, app string
		tags           []string
		exit           int
		stale          []string
		reason         string
	}{
		{name: "equal and newer", cli: equal, app: comment + newer, tags: stableTags},
		{name: "only CLI stale", cli: older, app: equal, tags: stableTags, exit: 1, stale: []string{staleCLI}},
		{name: "only app stale", cli: equal, app: comment + older, tags: stableTags, exit: 1, stale: []string{staleApp}},
		{name: "both stale", cli: older, app: older, tags: stableTags, exit: 1, stale: []string{staleCLI, staleApp}},
		{
			name: "large numeric components",
			cli:  `VERSION="${VERSION:-0.9007199254740992.9}"` + "\n",
			app:  `VERSION="${VERSION:-0.9007199254740993.0}"` + "\n",
			tags: []string{"v0.9007199254740992.9", "v0.9007199254740993.0"},
			exit: 1, stale: []string{"STALE install.sh: default 0.9007199254740992.9 is older than newest release tag v0.9007199254740993.0"},
		},
		{name: "outside Git", cli: equal, app: equal, exit: 2, reason: "not a git checkout"},
		{name: "no stable tag", cli: equal, app: equal, tags: stableTags[2:], exit: 2, reason: "no stable tag"},
		{name: "missing installer", cli: equal, tags: stableTags, exit: 2, reason: "install-app.sh: missing"},
		{name: "comment only", cli: comment, app: equal, tags: stableTags, exit: 2, reason: "install.sh: " + noDefault},
		{name: "unreadable default", cli: invalid, app: equal, tags: stableTags, exit: 2, reason: "install.sh: " + noDefault},
		{name: "stale with missing installer", cli: older, tags: stableTags, exit: 2, stale: []string{staleCLI}, reason: "install-app.sh: missing"},
		{name: "stale with unreadable default", cli: invalid, app: older, tags: stableTags, exit: 2, stale: []string{staleApp}, reason: "install.sh: " + noDefault},
		{name: "stale with duplicate assignment", cli: older, app: equal + newer, tags: stableTags, exit: 2, stale: []string{staleCLI}, reason: "install-app.sh: " + duplicate},
		{name: "exported duplicate", cli: equal + "  export VERSION=0.15.0\n", app: equal, tags: stableTags, exit: 2, reason: "install.sh: " + duplicate},
		{name: "readonly duplicate", cli: equal, app: equal + "\treadonly VERSION=0.15.0\n", tags: stableTags, exit: 2, reason: "install-app.sh: " + duplicate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			env := []string{
				"PATH=" + os.Getenv("PATH"),
				"HOME=" + dir,
				"GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_GLOBAL=/dev/null",
				"GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir),
			}
			if tc.tags != nil {
				git := func(args ...string) {
					t.Helper()
					cmd := exec.Command("git", args...)
					cmd.Dir, cmd.Env = dir, env
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("git %v: %v\n%s", args, err, out)
					}
				}
				git("init", "-q", "--template=")
				git("-c", "user.name=Installer Tests", "-c", "user.email=installer@example.com", "commit", "--allow-empty", "-qm", "Initial commit")
				for _, tag := range tc.tags {
					git("tag", tag)
				}
			}
			for index, body := range []string{tc.cli, tc.app} {
				if body != "" {
					writeExecutable(t, filepath.Join(dir, installerFiles[index]), body)
				}
			}
			cmd := exec.Command(script)
			cmd.Dir, cmd.Env = dir, env
			output, err := cmd.CombinedOutput()
			code := 0
			if err != nil {
				exit, ok := err.(*exec.ExitError)
				if !ok {
					t.Fatal(err)
				}
				code = exit.ExitCode()
			}
			if code != tc.exit {
				t.Errorf("exit code %d, want %d\n%s", code, tc.exit, output)
			}
			var stale []string
			for _, line := range strings.Split(string(output), "\n") {
				if strings.HasPrefix(line, "STALE") {
					stale = append(stale, line)
				}
			}
			if !slices.Equal(stale, tc.stale) {
				t.Errorf("stale lines %q, want %q\n%s", stale, tc.stale, output)
			}
			if tc.reason != "" {
				reasonAt := strings.Index(string(output), tc.reason)
				if reasonAt < 0 {
					t.Errorf("missing diagnostic %q in output:\n%s", tc.reason, output)
				} else if strings.LastIndex(string(output), "STALE ") > reasonAt {
					t.Errorf("diagnostic appeared before a stale line:\n%s", output)
				}
			}
		})
	}
}

// AC-003.2
func TestInstallerDefaultsDocumentation(t *testing.T) {
	body, err := os.ReadFile("../../docs/agent-setup.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, ok := strings.Cut(string(body), "### Install & platform traps\n")
	firstItem, _, _ := strings.Cut(section, "\n")
	if !ok || !strings.HasPrefix(firstItem, "- ") ||
		!strings.Contains(firstItem, "The defaults on `main` can differ from the release you want.") ||
		strings.Contains(firstItem, "0.17.0") {
		t.Fatalf("unexpected first item under Install & platform traps: %q", firstItem)
	}
}

// AC-005.1
func TestInstallerDriftTestRunsOnNonWindows(t *testing.T) {
	const path = "installer_drift_test.go"
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	firstLine, _, _ := strings.Cut(string(body), "\n")
	if firstLine != "//go:build !windows" {
		t.Errorf("%s first line is %q, want //go:build !windows", path, firstLine)
	}
	files := token.NewFileSet()
	parsed, err := parser.ParseFile(files, path, body, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(parsed, func(node ast.Node) bool {
		if call, ok := node.(*ast.CallExpr); ok {
			if fn, ok := call.Fun.(*ast.SelectorExpr); ok {
				switch fn.Sel.Name {
				case "Skip", "Skipf", "SkipNow":
					t.Errorf("%s calls %s", files.Position(call.Pos()), fn.Sel.Name)
				}
			}
		}
		return true
	})
}
