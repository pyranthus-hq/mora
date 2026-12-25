package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pyranthus-hq/mora/internal/appbundle"
)

func pairArchive(t *testing.T, change string) []byte {
	t.Helper()
	var out bytes.Buffer
	z := zip.NewWriter(&out)
	put := func(n string, b []byte, mode os.FileMode) {
		h := &zip.FileHeader{Name: n, Method: zip.Store}
		h.SetMode(mode)
		w, e := z.CreateHeader(h)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = w.Write(b); e != nil {
			t.Fatal(e)
		}
	}
	for i, app := range []string{"Mora.app", "Mora Status.app"} {
		if change == "missing status" && i == 1 || change == "missing mora" && i == 0 {
			continue
		}
		exe, id := "mora", "com.pyranthus.mora"
		if i == 1 {
			exe = "Mora Status"
			id = "com.pyranthus.mora-status"
		}
		version := "1.2.3"
		if change == "version" && i == 1 {
			version = "9.0.0"
		}
		plist := fmt.Sprintf(`<plist><dict><key>CFBundleIdentifier</key><string>%s</string><key>CFBundleExecutable</key><string>%s</string><key>CFBundleShortVersionString</key><string>%s</string><key>CFBundleVersion</key><string>%s</string></dict></plist>`, id, exe, version, version)
		put(app+"/Contents/Info.plist", []byte(plist), 0644)
		var b bytes.Buffer
		for _, v := range []uint32{0xfeedfacf, 0x100000c, 0, 2, 0, 0, 0, 0} {
			if e := binary.Write(&b, binary.LittleEndian, v); e != nil {
				t.Fatal(e)
			}
		}
		if change == "damaged" && i == 1 {
			b.Reset()
		}
		put(app+"/Contents/MacOS/"+exe, b.Bytes(), 0755)
	}
	backend := "Mora.app/Contents/MacOS/mora"
	if change == "backend" {
		backend = "/usr/local/bin/mora"
	}
	put("release-pair.json", []byte(fmt.Sprintf(`{"source":"b180f05514d84b4220fe890225cd132b2c98b03c","status_backend":%q}`, backend)), 0644)
	if change == "unsafe" {
		put("../outside", []byte("unsafe"), 0644)
	}
	if change == "symlink" {
		put("Mora Status.app/Contents/escape", []byte("/outside"), os.ModeSymlink|0777)
	}
	if e := z.Close(); e != nil {
		t.Fatal(e)
	}
	return out.Bytes()
}
func pairChecksums(b []byte) string {
	return fmt.Sprintf("%s  mora_1.2.3_darwin_amd64_app.zip\n%x  mora_1.2.3_darwin_arm64_app.zip\n", strings.Repeat("a", 64), sha256.Sum256(b))
}
func pairRun(t *testing.T, b []byte, checksums string) (int, string, string) {
	t.Helper()
	d := t.TempDir()
	a, c, o, m := filepath.Join(d, "mora_1.2.3_darwin_arm64_app.zip"), filepath.Join(d, "checksums-app.txt"), filepath.Join(d, "mora.rb"), filepath.Join(d, "pair.json")
	for p, data := range map[string][]byte{a: b, c: []byte(checksums)} {
		if e := os.WriteFile(p, data, 0600); e != nil {
			t.Fatal(e)
		}
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--tag", "v1.2.3", "--checksums", c, "--archive", a, "--pair-manifest", m, "--out", o}, &stdout, &stderr)
	if code != 0 {
		if _, e := os.Stat(o); !os.IsNotExist(e) {
			t.Fatal("rejected release emitted cask")
		}
		return code, "", stderr.String()
	}
	body, e := os.ReadFile(o)
	if e != nil {
		t.Fatal(e)
	}
	manifest, e := os.ReadFile(m)
	if e != nil {
		t.Fatal(e)
	}
	return code, string(body), string(manifest)
}

// AC-002.2 AC-002.6 AC-002.7: portable identity binding and explicit outstanding release gates.
// AC-004.1 AC-003.3: included in the repository-wide go test ./... gate.
func TestProductionPairPortable(t *testing.T) {
	b := pairArchive(t, "")
	code, body, m := pairRun(t, b, pairChecksums(b))
	if code != 0 {
		t.Fatal(m)
	}
	for _, s := range []string{`app "Mora.app"`, `app "Mora Status.app"`, `binary "#{appdir}/Mora.app/Contents/MacOS/mora", target: "mora"`, `darwin_arm64_app.zip`, `depends_on arch: :arm64`} {
		if !strings.Contains(body, s) {
			t.Fatalf("missing %s", s)
		}
	}
	_, again, manifest := pairRun(t, b, pairChecksums(b))
	if body != again || m != manifest {
		t.Fatal("not deterministic")
	}
	var p appbundle.PairManifest
	if e := json.Unmarshal([]byte(m), &p); e != nil {
		t.Fatal(e)
	}
	if p.Source != "b180f05514d84b4220fe890225cd132b2c98b03c" || len(p.BundleIDs) != 2 || p.BundleIDs[0] != "com.pyranthus.mora" || p.BundleIDs[1] != "com.pyranthus.mora-status" || len(p.Versions) != 2 || p.Versions[0] != "1.2.3" || p.Versions[1] != "1.2.3" || p.CLIIdentity != "com.pyranthus.mora:mora" || p.StatusBackend != "Mora.app/Contents/MacOS/mora" || p.ArchiveSHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) || p.CaskSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) || len(p.CLISHA256) != 64 {
		t.Fatal(m)
	}
	for _, s := range []string{"real app identities", "CLI link and version", "Status-to-CLI handshake", "upgrade", "uninstall", "signature of exact pair", "notarization of exact pair"} {
		if !strings.Contains(m, s) {
			t.Fatal(s)
		}
	}
	t.Log("portable pair controls passed without Homebrew, guest or signing credentials; all seven release qualification checks outstanding")
}

// AC-002.1: unsafe checksum controls.
func TestProductionPairChecksumRefusals(t *testing.T) {
	b := pairArchive(t, "")
	good := pairChecksums(b)
	for _, s := range []string{"", strings.Split(good, "\n")[0] + "\n", good + good, "malformed", strings.ToUpper(good), strings.ReplaceAll(good, fmt.Sprintf("%x", sha256.Sum256(b)), strings.Repeat("b", 64))} {
		if code, _, err := pairRun(t, b, s); code == 0 {
			t.Fatal("accepted invalid checksum", err)
		}
	}
}

// AC-002.3 AC-002.4: distinct bundle failures and wrong CLI target.
func TestProductionPairBundleRefusals(t *testing.T) {
	nonzip := []byte("not a zip archive")
	if code, _, err := pairRun(t, nonzip, pairChecksums(nonzip)); code == 0 || !strings.Contains(err, "damaged companion bundle") {
		t.Fatalf("non-ZIP release accepted: %d %s", code, err)
	}
	for change, want := range map[string]string{"missing status": "missing companion bundle", "missing mora": "missing companion bundle", "damaged": "damaged companion bundle", "version": "incompatible companion bundle", "backend": "incompatible companion bundle", "unsafe": "unsafe archive member", "symlink": "unsafe archive member"} {
		t.Run(change, func(t *testing.T) {
			b := pairArchive(t, change)
			if code, _, err := pairRun(t, b, pairChecksums(b)); code == 0 || !strings.Contains(err, want) {
				t.Fatalf("%d %s", code, err)
			}
			if strings.HasPrefix(change, "missing") {
				if _, e := appbundle.GenerateCask("v1.2.3", strings.NewReader(pairChecksums(b)), false); e != nil {
					t.Fatal("historical renderer rejected single app", e)
				}
			}
		})
	}
	b := pairArchive(t, "")
	if _, _, e := appbundle.GeneratePairCask("v1.2.3", strings.NewReader(pairChecksums(b)), b, "/wrong/mora"); e == nil || !strings.Contains(e.Error(), "wrong CLI link target") {
		t.Fatal(e)
	}
}

// AC-002.1 AC-003.1 AC-003.2: explicit historical modes match unchanged goldens.
func TestHistoricalExplicitGolden(t *testing.T) {
	for _, app := range []string{"mora", "status"} {
		t.Run(app, func(t *testing.T) {
			d := t.TempDir()
			c := filepath.Join(d, "sum")
			tag, sum, golden := "v1.2.3", strings.Repeat("a", 64)+"  mora_1.2.3_darwin_amd64_app.zip\n"+strings.Repeat("b", 64)+"  mora_1.2.3_darwin_arm64_app.zip\n", "mora.golden.rb"
			if app == "status" {
				tag = "mora-status-v1.0.0"
				sum = strings.Repeat("c", 64) + "  mora-status_1.0.0_arm64.zip\n"
				golden = "mora-status.golden.rb"
			}
			if e := os.WriteFile(c, []byte(sum), 0600); e != nil {
				t.Fatal(e)
			}
			var out, err bytes.Buffer
			if run([]string{"--app", app, "--tag", tag, "--checksums", c, "--out", "-"}, &out, &err) != 0 {
				t.Fatal(err.String())
			}
			want, e := os.ReadFile(filepath.Join("../../internal/appbundle/testdata", golden))
			if e != nil {
				t.Fatal(e)
			}
			if !bytes.Equal(out.Bytes(), bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))) {
				t.Fatal("golden drift")
			}
		})
	}
}

// AC-001.1 AC-001.2 AC-001.3 AC-001.4: ordinary repo-owned entry point,
// including the production single-app failure and byte-stable outputs.
func TestReleasePreparationPairEntry(t *testing.T) {
	d := t.TempDir()
	a, c, m, o := filepath.Join(d, "archive.zip"), filepath.Join(d, "checksums-app.txt"), filepath.Join(d, "pair.json"), filepath.Join(d, "mora.rb")
	invoke := func(b []byte) ([]byte, error) {
		t.Helper()
		if e := os.WriteFile(a, b, 0600); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(c, []byte(pairChecksums(b)), 0600); e != nil {
			t.Fatal(e)
		}
		cmd := exec.Command("go", "run", "./cmd/gencask", "--tag", "v1.2.3", "--archive", a, "--checksums", c, "--pair-manifest", m, "--out", o)
		cmd.Dir = "../.."
		return cmd.CombinedOutput()
	}
	b := pairArchive(t, "")
	if out, e := invoke(b); e != nil {
		t.Fatalf("%s: %v", out, e)
	}
	body, e := os.ReadFile(o)
	if e != nil {
		t.Fatal(e)
	}
	manifest, e := os.ReadFile(m)
	if e != nil {
		t.Fatal(e)
	}
	for _, want := range []string{`app "Mora.app"`, `app "Mora Status.app"`, `binary "#{appdir}/Mora.app/Contents/MacOS/mora", target: "mora"`} {
		if !bytes.Contains(body, []byte(want)) {
			t.Fatal(want)
		}
	}
	if out, e := invoke(b); e != nil {
		t.Fatalf("%s: %v", out, e)
	}
	again, e := os.ReadFile(o)
	if e != nil {
		t.Fatal(e)
	}
	pair, e := os.ReadFile(m)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(body, again) || !bytes.Equal(manifest, pair) {
		t.Fatal("non-deterministic entry point")
	}
	if e := os.Remove(o); e != nil {
		t.Fatal(e)
	}
	out, e := invoke(pairArchive(t, "missing status"))
	if e == nil || !strings.Contains(string(out), "missing companion bundle: Mora Status.app") {
		t.Fatalf("%s: %v", out, e)
	}
	if _, e := os.Stat(o); !os.IsNotExist(e) {
		t.Fatal("single-app archive emitted cask")
	}
}

// AC-002.5: disposable 0.17.0 layout, then pair upgrade, rollback, uninstall.
func TestPairPortableTransitions(t *testing.T) {
	d := t.TempDir()
	apps, link := filepath.Join(d, "Applications"), filepath.Join(d, "mora")
	vault, settings := filepath.Join(d, "vault.md"), filepath.Join(d, "settings.yaml")
	for _, p := range []string{vault, settings} {
		if e := os.WriteFile(p, []byte("owner bytes\x00\xff"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	target := filepath.Join(apps, "Mora.app/Contents/MacOS/mora")
	archive := pairArchive(t, "")
	_, candidate, result := pairRun(t, archive, pairChecksums(archive))
	if candidate == "" {
		t.Fatal(result)
	}
	baselineBytes, e := appbundle.GenerateCask("v0.17.0", strings.NewReader(strings.ReplaceAll(pairChecksums(archive), "1.2.3", "0.17.0")), false)
	if e != nil {
		t.Fatal(e)
	}
	install := func(version string, pair bool) {
		t.Helper()
		cask := string(baselineBytes)
		if pair {
			cask = candidate
		}
		if !strings.Contains(cask, `binary "#{appdir}/Mora.app/Contents/MacOS/mora", target: "mora"`) || !strings.Contains(cask, `app "Mora.app"`) || strings.Contains(cask, `app "Mora Status.app"`) != pair || strings.Contains(cask, "zap ") {
			t.Fatal("unsafe transition cask", cask)
		}
		if e := os.MkdirAll(filepath.Dir(target), 0700); e != nil {
			t.Fatal(e)
		}
		if e := os.WriteFile(target, []byte(version), 0755); e != nil {
			t.Fatal(e)
		}
		if pair {
			if e := os.MkdirAll(filepath.Join(apps, "Mora Status.app"), 0700); e != nil {
				t.Fatal(e)
			}
		}
		if e := os.Symlink(target, link); e != nil {
			t.Fatal(e)
		}
	}
	userDataOK := func() bool {
		for _, p := range []string{vault, settings} {
			b, e := os.ReadFile(p)
			if e != nil || string(b) != "owner bytes\x00\xff" {
				return false
			}
		}
		return true
	}
	// Each independent byte corruption must be detected by the same control
	// used at every transition.
	for _, p := range []string{vault, settings} {
		if e := os.WriteFile(p, []byte("changed byte"), 0600); e != nil {
			t.Fatal(e)
		}
		if userDataOK() {
			t.Fatal("accepted changed user data", p)
		}
		if e := os.WriteFile(p, []byte("owner bytes\x00\xff"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	check := func(version string, pair bool) {
		t.Helper()
		if !userDataOK() {
			t.Fatal("user data changed")
		}
		if version == "" {
			if _, e := os.Lstat(link); !os.IsNotExist(e) {
				t.Fatal("link left after uninstall")
			}
			return
		}
		got, e := os.Readlink(link)
		if e != nil || got != target {
			t.Fatal("CLI link", got, e)
		}
		b, e := os.ReadFile(link)
		if e != nil || string(b) != version {
			t.Fatal("CLI version")
		}
		_, e = os.Stat(filepath.Join(apps, "Mora Status.app"))
		if (e == nil) != pair {
			t.Fatal("companion presence", e)
		}
	}
	remove := func() {
		t.Helper()
		if e := os.Remove(link); e != nil {
			t.Fatal(e)
		}
		if e := os.RemoveAll(apps); e != nil {
			t.Fatal(e)
		}
	}
	install("0.17.0", false)
	check("0.17.0", false)
	remove()
	install("1.2.3", true)
	check("1.2.3", true)
	remove()
	install("0.17.0", false)
	check("0.17.0", false)
	remove()
	check("", false)
}
