package appbundle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// AC-003.1 AC-003.2: production golden bytes and the shared stanza writer.
func TestOneInstallSharedRenderer(t *testing.T) {
	production, err := GenerateCask("v1.2.3", strings.NewReader(testManifest), false)
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/mora.golden.rb")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(production, bytes.ReplaceAll(golden, []byte("\r\n"), []byte("\n"))) {
		t.Fatal("production golden changed")
	}
	fixture, err := GenerateFixtureCask("http://127.0.0.1:18743/positive.zip", strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	var shared bytes.Buffer
	renderInstallStanzas(&shared, []string{"Mora.app"}, true)
	if !bytes.Contains(production, shared.Bytes()) {
		t.Fatal("production does not use shared stanzas")
	}
	var pair bytes.Buffer
	renderInstallStanzas(&pair, []string{"Mora.app", "Mora Status.app"}, true)
	if !bytes.Contains(fixture, pair.Bytes()) {
		t.Fatal("fixture does not use shared stanzas")
	}
}

// fixtureInstallAssertion is portable assertion logic. Signature observations
// are injected; only the explicit guest release check can establish codesign.
func fixtureInstallAssertion(appdir, link string, ids, signatures map[string]string) error {
	for _, app := range []struct{ name, id, exe string }{
		{"Mora.app", "org.example.fixture.mora", "mora"},
		{"Mora Status.app", "org.example.fixture.mora-status", "status"},
	} {
		if ids[app.name] != app.id {
			return errors.New("missing or wrong bundle ID: " + app.name)
		}
		if signatures[app.name] != app.id {
			return errors.New("strict signature failure: " + app.name)
		}
		info, err := os.Stat(filepath.Join(appdir, app.name, "Contents", "MacOS", app.exe))
		if err != nil || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0111 == 0) {
			return errors.New("missing executable: " + app.name)
		}
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return errors.New("missing link")
	}
	resolved, err := filepath.EvalSymlinks(link)
	expected := filepath.Join(appdir, "Mora.app", "Contents", "MacOS", "mora")
	canonicalExpected, expectedErr := filepath.EvalSymlinks(expected)
	if err != nil || expectedErr != nil || resolved != canonicalExpected {
		return errors.New("wrong link")
	}
	return nil
}

// AC-001.2 AC-001.3 AC-001.8: portable models of identity and link
// assertions; these do not establish a real Homebrew installation.
// AC-001.4 AC-001.5: this evidence is synthetic packaging only.
// AC-004.1 AC-001.6 AC-001.7 AC-001.9 AC-001.10:
// These criteria require the separately executed, pinned guest producer and
// receipt, including provenance, isolation, manifest rejection and three real
// installations. This portable test is not evidence that those checks passed.
// AC-004.2 AC-005.1 AC-005.2: the external portable acceptance script must
// independently require the three exact named PASS markers; no guest is
// implicitly invoked here. Historical missing-test controls remain external.
func TestOneInstallHomebrew(t *testing.T) {
	t.Log("Synthetic packaging only; real installation and negative controls require the explicit guest release check.")
	root := t.TempDir()
	appdir := filepath.Join(root, "apps")
	ids := map[string]string{"Mora.app": "org.example.fixture.mora", "Mora Status.app": "org.example.fixture.mora-status"}
	signatures := map[string]string{}
	for name, id := range ids {
		signatures[name] = id
		exe := "mora"
		if name == "Mora Status.app" {
			exe = "status"
		}
		path := filepath.Join(appdir, name, "Contents", "MacOS", exe)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("synthetic"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "mora")
	target := filepath.Join(appdir, "Mora.app", "Contents", "MacOS", "mora")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if err := fixtureInstallAssertion(appdir, link, ids, signatures); (err == nil) != want {
			t.Fatalf("assertion=%v, want success %v", err, want)
		}
	}
	check(true)
	for _, name := range []string{"Mora.app", "Mora Status.app"} {
		original := ids[name]
		for _, bad := range []string{"", "wrong"} {
			ids[name] = bad
			check(false)
		}
		ids[name] = original
		signatures[name] = "broken"
		check(false)
		signatures[name] = original
		exe := "mora"
		if name == "Mora Status.app" {
			exe = "status"
		}
		path := filepath.Join(appdir, name, "Contents", "MacOS", exe)
		if err := os.Rename(path, path+".held"); err != nil {
			t.Fatal(err)
		}
		check(false)
		if err := os.Rename(path+".held", path); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.WriteFile(filepath.Join(root, "outside"), []byte("outside"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{filepath.Join(root, "missing"), filepath.Join(appdir, "Mora Status.app", "Contents", "MacOS", "status"), filepath.Join(root, "outside")} {
		if err := os.Symlink(bad, link); err != nil {
			t.Fatal(err)
		}
		check(false)
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
}
