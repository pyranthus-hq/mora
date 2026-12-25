package httpservice

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

type Config struct{ StateDir string }

func environment() map[string]string {
	m := map[string]string{}
	for _, k := range []string{"MORA_CONFIG_DIR", "MORA_VAULT", "MORA_PORT"} {
		if v := os.Getenv(k); v != "" {
			m[k] = v
		}
	}
	return m
}
func serveHTTPPlist(cfg Config, exe string) string { return Plist(cfg.StateDir, exe, environment()) }
func serveHTTPSystemdUnit(cfg Config, exe string) string {
	return SystemdUnit(cfg.StateDir, exe, environment())
}
func sawCall(calls [][]string, name, sub string) bool {
	for _, c := range calls {
		if len(c) >= 2 && c[0] == name && c[1] == sub {
			return true
		}
	}
	return false
}

func TestServeHTTPPlistRenders(t *testing.T) {
	t.Setenv("MORA_CONFIG_DIR", "/tmp/isolated-vault")
	t.Setenv("MORA_PORT", "")
	cfg := Config{StateDir: "/state"}
	p := serveHTTPPlist(cfg, "/usr/local/bin/mora")

	for _, want := range []string{
		"<key>Label</key><string>com.mora.serve-http</string>",
		"<string>/usr/local/bin/mora</string><string>serve</string><string>http</string>",
		"<key>RunAtLoad</key><true/>",
		"<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>",
		"<key>ThrottleInterval</key><integer>30</integer>",
		"<key>MORA_CONFIG_DIR</key><string>/tmp/isolated-vault</string>",
		filepath.Join("/state", "serve-http.out.log"),
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist missing %q\n---\n%s", want, p)
		}
	}
	// KeepAlive must NOT be the bare-true form that respawns even on clean exit.
	if strings.Contains(p, "<key>KeepAlive</key><true/>") {
		t.Error("KeepAlive must be {SuccessfulExit:false}, not bare true")
	}
}

func TestServeHTTPSystemdUnitRenders(t *testing.T) {
	t.Setenv("MORA_CONFIG_DIR", "/tmp/v")
	t.Setenv("MORA_PORT", "8899")
	cfg := Config{StateDir: "/state"}
	u := serveHTTPSystemdUnit(cfg, "/opt/mora")
	for _, want := range []string{
		"ExecStart=/opt/mora serve http",
		"Restart=on-failure",
		"Environment=MORA_CONFIG_DIR=/tmp/v",
		"Environment=MORA_PORT=8899",
		"WantedBy=default.target",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("systemd unit missing %q\n---\n%s", want, u)
		}
	}
}

func TestWindowsInstallUninstallAndStatus(t *testing.T) {
	var calls [][]string
	run := func(name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return nil, nil
	}
	var out strings.Builder
	o := Options{GOOS: "windows", Executable: `C:\mora.exe`, Port: 8787, Stdout: &out, RunCommand: run, PortFree: func(int) bool { return true }, Healthy: func(int) bool { return true }}
	if err := Install(o); err != nil {
		t.Fatal(err)
	}
	if err := Status(o); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(o); err != nil {
		t.Fatal(err)
	}
	if !sawCall(calls, "schtasks", "/Create") || !sawCall(calls, "schtasks", "/Delete") {
		t.Fatalf("calls=%v", calls)
	}
	if !strings.Contains(out.String(), "service installed: true") {
		t.Fatalf("out=%q", out.String())
	}
}
func TestLinuxUninstallAndDarwinStatus(t *testing.T) {
	home := t.TempDir()
	unit := systemdUserUnitPath(home)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	o := Options{GOOS: "linux", Home: home, Port: 8787, Stdout: &out, Healthy: func(int) bool { return false }, RunCommand: func(string, ...string) ([]byte, error) { return nil, nil }}
	if err := Uninstall(o); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatalf("unit remains: %v", err)
	}
	plist := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
	if err := os.MkdirAll(filepath.Dir(plist), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plist, []byte("plist"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	o.GOOS = "darwin"
	o.Healthy = func(int) bool { return true }
	if err := Status(o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "service installed: true") || !strings.Contains(out.String(), "true") {
		t.Fatalf("status=%q", out.String())
	}
}

func TestHealthyRequiresHTTP200(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	i := strings.LastIndex(srv.URL, ":")
	port, err := strconv.Atoi(srv.URL[i+1:])
	if err != nil {
		t.Fatal(err)
	}
	if !Healthy(port) {
		t.Fatal("200 health probe failed")
	}
	status = http.StatusServiceUnavailable
	if Healthy(port) {
		t.Fatal("non-200 health accepted")
	}
	if Healthy(1) {
		t.Fatal("closed port accepted")
	}
}

func TestServeHTTPPlistEscapesDynamicValues(t *testing.T) {
	for _, component := range []string{"plain", "A&B <Tools> 'quoted' \"Résumé\""} {
		t.Run(component, func(t *testing.T) {
			stateDir := filepath.Join(t.TempDir(), component)
			exe := filepath.Join(t.TempDir(), component, "mora")
			environment := map[string]string{
				"MORA_CONFIG_DIR": filepath.Join(t.TempDir(), component, "config"),
				"MORA_VAULT":      filepath.Join(t.TempDir(), component, "vault"),
				"MORA_PORT":       "7777",
			}
			if component != "plain" {
				environment["MORA_PORT"] += "&<value>\"'"
			}
			var decoded struct {
				XMLName xml.Name `xml:"plist"`
				Dict    struct {
					Values    []string `xml:"string"`
					Arguments struct {
						Values []string `xml:"string"`
					} `xml:"array"`
					Dictionaries []struct {
						Keys   []string `xml:"key"`
						Values []string `xml:"string"`
					} `xml:"dict"`
				} `xml:"dict"`
			}
			plist := Plist(stateDir, exe, environment)
			if err := xml.Unmarshal([]byte(plist), &decoded); err != nil {
				t.Fatalf("invalid launchd XML: %v", err)
			}
			wantValues := []string{Label, filepath.Join(stateDir, "serve-http.out.log"), filepath.Join(stateDir, "serve-http.err.log")}
			if !reflect.DeepEqual(decoded.Dict.Values, wantValues) || !reflect.DeepEqual(decoded.Dict.Arguments.Values, []string{exe, "serve", "http"}) {
				t.Fatalf("paths did not round-trip: %+v", decoded.Dict)
			}
			keys, values := EnvVars(environment)
			if len(decoded.Dict.Dictionaries) != 2 || !reflect.DeepEqual(decoded.Dict.Dictionaries[1].Keys, keys) || !reflect.DeepEqual(decoded.Dict.Dictionaries[1].Values, values) {
				t.Fatalf("environment or plist structure changed: %+v", decoded.Dict.Dictionaries)
			}
		})
	}
}
