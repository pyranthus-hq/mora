package mora

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// remoteExposeRun runs `mora remote expose` and returns stdout and the error.
func remoteExposeRun(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr strings.Builder
	err := Run(testCtx(t), append([]string{"remote", "expose"}, args...), &stdout, &stderr, strings.NewReader(""))
	return stdout.String(), err
}

// remoteExposeJSON decodes the receipt by its wire names, so these tests pin
// what a caller reads rather than the Go struct.
func remoteExposeJSON(t *testing.T, args ...string) map[string]any {
	t.Helper()
	raw, err := remoteExposeRun(t, append(args, "--json")...)
	if err != nil {
		t.Fatalf("remote expose %v: %v", args, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, raw)
	}
	return got
}

func remoteExposeArgv(t *testing.T, payload map[string]any, key string) []string {
	t.Helper()
	list, ok := payload[key].([]any)
	if !ok {
		t.Fatalf("receipt has no %s command: %v", key, payload)
	}
	argv := make([]string, 0, len(list))
	for _, v := range list {
		argv = append(argv, v.(string))
	}
	return argv
}

// hostStatus starts the server a printed listen command describes and reports
// the status a request with the given Host header receives.
func hostStatus(t *testing.T, listen []string, host string) int {
	t.Helper()
	i := slices.Index(listen, "--allow-host")
	if i < 0 || i+1 >= len(listen) {
		t.Fatalf("listen command has no --allow-host value: %v", listen)
	}
	srv := newMCPHTTPServer(mcpHTTPDefaultPort, splitList(listen[i+1]), func() (agentsStore, error) {
		return agentsStore{}, nil
	})
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/healthz", nil)
	req.Host = host
	rec := httptest.NewRecorder()
	srv.handler(testCtx(t)).ServeHTTP(rec, req)
	return rec.Code
}

func TestRemoteExposeReportsUnreadableProfiles(t *testing.T) {
	withTempHome(t)
	// A machine with no config and no profiles still gets the commands.
	out, err := remoteExposeRun(t)
	if err != nil || !strings.Contains(out, "No active agent profiles yet") {
		t.Fatalf("uninitialized: err = %v\n%s", err, out)
	}

	run(t, "init")
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{"{not-json", `{"schema":999}`} {
		if err := os.WriteFile(agentsStorePath(cfg), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{nil, {"--json"}} {
			out, err := remoteExposeRun(t, args...)
			if err == nil || !strings.Contains(err.Error(), filepath.Base(agentsStorePath(cfg))) {
				t.Errorf("profiles %q, args %v: err = %v, want the read error\n%s", body, args, err, out)
			}
			if out != "" {
				t.Errorf("profiles %q, args %v: printed output beside the error:\n%s", body, args, out)
			}
		}
	}
}

func TestRemoteExposeReportsUnreadableConfig(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ConfigDir, "config.toml")
	for _, line := range []string{"[broken", "[future # note=a"} {
		if err := os.WriteFile(path, []byte("# note\n"+line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{nil, {"--json"}} {
			out, err := remoteExposeRun(t, args...)
			if err == nil || !strings.Contains(err.Error(), "config.toml:2:") {
				t.Errorf("config.toml line %q, args %v: err = %v, want the file and line", line, args, err)
			}
			if out != "" {
				t.Errorf("config.toml line %q, args %v: printed output beside the error:\n%s", line, args, out)
			}
		}
	}
	// A directory in the file's place is unreadable on every platform.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := remoteExposeRun(t); err == nil {
		t.Fatalf("unreadable config.toml reported success:\n%s", out)
	}
}

func TestRemoteExposeRefusesBadHostname(t *testing.T) {
	withTempHome(t)
	for _, host := range []string{
		"https://node.example.ts.net/",
		"https://node.example.ts.net",
		"node.example.ts.net/",
		"node.example.ts.net/mcp",
		" node.example.ts.net",
		"node.example.ts.net.",
		"a.example,b.example",
		"user@node.example.ts.net",
		"node.example;id",
		// The port belongs to --funnel-port; accepting it here would print
		// host:8443:8443.
		"node.example.ts.net:8443",
		"node.example.ts.net:443",
		"[2001:db8::1]",
		".",
		hostnamePlaceholder,
	} {
		out, err := remoteExposeRun(t, "--hostname", host)
		if err == nil || !strings.Contains(err.Error(), "invalid --hostname") {
			t.Errorf("--hostname %q: err = %v, want invalid --hostname", host, err)
		}
		if out != "" {
			t.Errorf("--hostname %q printed commands beside the refusal", host)
		}
	}
}

func TestMCPServeHTTPRefusesBadAllowHost(t *testing.T) {
	withTempHome(t)
	// No profile exists, so a value that passes validation stops at the profile
	// check and no case here ever opens a port.
	serve := func(allow string) error {
		var out strings.Builder
		return cmdMCPServeHTTP(testCtx(t), []string{"--allow-host", allow}, &out, &out)
	}
	for _, allow := range []string{
		"https://node.example.ts.net/",
		"node.example.ts.net/mcp",
		"node.example.ts.net:0",
		"node.example.ts.net,https://other.example",
		"127.0.0.1:nope",
		"*.trycloudflare.com",
		".",
		"..",
		":443",
		"node.example.ts.net,.",
		"node.example.ts.net:8443:443",
		hostnamePlaceholder,
	} {
		if err := serve(allow); err == nil || !strings.Contains(err.Error(), "invalid --allow-host") {
			t.Errorf("--allow-host %q: err = %v, want invalid --allow-host", allow, err)
		}
	}
	for _, allow := range []string{
		"",
		"node.example.ts.net",
		"node.example.ts.net.",
		"node.example.ts.net:8443",
		"node.example.ts.net:8443, abc-def.trycloudflare.com",
		// A local port forward reaches the server under another loopback port.
		"127.0.0.1:9999",
	} {
		if err := serve(allow); err == nil || !strings.Contains(err.Error(), "no active agent profiles") {
			t.Errorf("--allow-host %q: err = %v, want it to pass validation", allow, err)
		}
	}
}

func TestRemoteExposeFunnelAvoidsCompanionPort(t *testing.T) {
	withTempHome(t)
	const host = "node.example.ts.net"
	for _, tc := range []struct {
		args       []string
		port       string
		authority  string
		wrongHosts []string
	}{
		{nil, "8443", host + ":8443", []string{host, host + ":443", host + ":10000"}},
		{[]string{"--funnel-port", "8443"}, "8443", host + ":8443", []string{host}},
		{[]string{"--funnel-port", "10000"}, "10000", host + ":10000", []string{host, host + ":8443"}},
		{[]string{"--funnel-port", "443"}, "443", host, []string{host + ":8443"}},
	} {
		got := remoteExposeJSON(t, append([]string{"--hostname", host}, tc.args...)...)
		funnel := strings.Join(remoteExposeArgv(t, got, "funnel_command"), " ")
		if want := "tailscale funnel --bg --https=" + tc.port + " http://127.0.0.1:7780"; funnel != want {
			t.Errorf("%v: funnel = %q, want %q", tc.args, funnel, want)
		}
		off := strings.Join(remoteExposeArgv(t, got, "funnel_off_command"), " ")
		if want := "tailscale funnel --https=" + tc.port + " off"; off != want {
			t.Errorf("%v: off = %q, want %q", tc.args, off, want)
		}
		if got["allow_host"] != tc.authority {
			t.Errorf("%v: allow_host = %v, want %q", tc.args, got["allow_host"], tc.authority)
		}
		listen := remoteExposeArgv(t, got, "listen_command")
		if code := hostStatus(t, listen, tc.authority); code != http.StatusOK {
			t.Errorf("%v: Host %q got %d from its own listen command", tc.args, tc.authority, code)
		}
		for _, wrong := range tc.wrongHosts {
			if code := hostStatus(t, listen, wrong); code != http.StatusForbidden {
				t.Errorf("%v: Host %q got %d, want 403", tc.args, wrong, code)
			}
		}
	}

	// Port 443 stays available, with the collision stated.
	if human, err := remoteExposeRun(t, "--hostname", host, "--funnel-port", "443"); err != nil || !strings.Contains(human, "mora companion expose") {
		t.Errorf("--funnel-port 443 does not name the companion collision: err = %v\n%s", err, human)
	}

	for port, want := range map[string]bool{"443": true, "8443": false} {
		note, _ := remoteExposeJSON(t, "--funnel-port", port)["note"].(string)
		if strings.Contains(note, "mora companion expose") != want {
			t.Errorf("--funnel-port %s: companion warning in note = %v, want %v: %q", port, !want, want, note)
		}
	}

	human, err := remoteExposeRun(t, "--hostname", host)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"'tailscale' 'funnel' '--bg' '--https=8443'",
		"'tailscale' 'funnel' '--https=8443' 'off'",
		"'--allow-host' '" + host + ":8443'",
		"https://" + host + ":8443/mcp",
	} {
		if !strings.Contains(human, want) {
			t.Errorf("human output missing %q:\n%s", want, human)
		}
	}
	if strings.Contains(human, "--https=443") {
		t.Errorf("default output publishes on the companion's port:\n%s", human)
	}

	for _, bad := range []string{"0", "-1", "80", "8080", "65536"} {
		if _, err := remoteExposeRun(t, "--funnel-port", bad); err == nil || !strings.Contains(err.Error(), "invalid --funnel-port") {
			t.Errorf("--funnel-port %s: err = %v, want invalid --funnel-port", bad, err)
		}
	}
}

func TestRemoteExposeCloudflareHasItsOwnListenCommand(t *testing.T) {
	withTempHome(t)
	const funnelHost, quickHost = "node.example.ts.net", "abc-def.trycloudflare.com"

	// With a Tailscale name, the quick tunnel's name is not known yet.
	got := remoteExposeJSON(t, "--hostname", funnelHost)
	if code := hostStatus(t, remoteExposeArgv(t, got, "listen_command"), quickHost); code != http.StatusForbidden {
		t.Errorf("the Funnel listen command answered a Cloudflare host with %d", code)
	}
	listen := remoteExposeArgv(t, got, "cloudflare_listen_command")
	if last := listen[len(listen)-1]; last != quickTunnelPlaceholder {
		t.Errorf("cloudflare --allow-host = %q, want the placeholder", last)
	}
	// The operator pastes the assigned name over the placeholder.
	listen[len(listen)-1] = quickHost
	if code := hostStatus(t, listen, quickHost); code != http.StatusOK {
		t.Errorf("Host %q got %d from the Cloudflare listen command", quickHost, code)
	}
	if code := hostStatus(t, listen, funnelHost+":8443"); code != http.StatusForbidden {
		t.Errorf("the Cloudflare listen command answered the Funnel host with %d", code)
	}

	// With the assigned name, the Cloudflare command is ready to paste, and the
	// name does not leak into the Funnel command it can never match.
	got = remoteExposeJSON(t, "--hostname", quickHost)
	if code := hostStatus(t, remoteExposeArgv(t, got, "cloudflare_listen_command"), quickHost); code != http.StatusOK {
		t.Errorf("Host %q got %d from the filled-in Cloudflare listen command", quickHost, code)
	}
	if funnel := strings.Join(remoteExposeArgv(t, got, "listen_command"), " "); strings.Contains(funnel, "trycloudflare") {
		t.Errorf("Funnel listen command carries a Cloudflare host: %s", funnel)
	}

	if note, _ := got["note"].(string); !strings.Contains(note, "cloudflare_command starts a new quick tunnel") {
		t.Errorf("receipt does not say cloudflare_command is for a new tunnel: %q", note)
	}

	// That name belongs to a running tunnel. Starting another one would assign a
	// different name, and the server command beside it would answer 403.
	human, err := remoteExposeRun(t, "--hostname", quickHost)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(human, "'cloudflared'") {
		t.Errorf("known quick tunnel: output tells the operator to start another one:\n%s", human)
	}
	for _, want := range []string{
		"Keep the quick tunnel",
		"'--allow-host' '" + quickHost + "'",
		"https://" + quickHost + "/mcp",
		"A new quick tunnel gets a new name",
	} {
		if !strings.Contains(human, want) {
			t.Errorf("known quick tunnel: output missing %q:\n%s", want, human)
		}
	}

	human, err = remoteExposeRun(t, "--hostname", funnelHost)
	if err != nil {
		t.Fatal(err)
	}
	tunnel := strings.Index(human, "'cloudflared' 'tunnel'")
	serve := strings.Index(human, "'--allow-host' '"+quickTunnelPlaceholder+"'")
	if tunnel < 0 || serve < tunnel {
		t.Errorf("human output must start the quick tunnel before its server (tunnel at %d, server at %d):\n%s", tunnel, serve, human)
	}
}

func TestMCPHTTPAllowHostPorts(t *testing.T) {
	for _, tc := range []struct {
		allow, host string
		want        int
	}{
		{"node.example.ts.net:8443", "NODE.example.ts.net:8443", http.StatusOK},
		{"node.example.ts.net:8443", "node.example.ts.net", http.StatusForbidden},
		// 443 is the port a client leaves out, so both spellings are one host.
		{"node.example.ts.net:443", "node.example.ts.net", http.StatusOK},
		{"node.example.ts.net:443", "node.example.ts.net:443", http.StatusOK},
		{"node.example.ts.net", "node.example.ts.net:443", http.StatusOK},
		{"node.example.ts.net", "node.example.ts.net:8443", http.StatusForbidden},
		{"127.0.0.1:9999", "127.0.0.1:9999", http.StatusOK},
		{"[2001:db8::1]:443", "[2001:db8::1]", http.StatusOK},
		{"[2001:db8::1]", "[2001:db8::1]:443", http.StatusOK},
		// Two ports are not an authority, whichever side sends them.
		{"node.example.ts.net:8443", "node.example.ts.net:8443:443", http.StatusForbidden},
		{"node.example.ts.net:8443:443", "node.example.ts.net:8443", http.StatusForbidden},
		// An empty name is never an allowed host.
		{".", "", http.StatusForbidden},
		{".", ":443", http.StatusForbidden},
		{":443", "", http.StatusForbidden},
	} {
		if code := hostStatus(t, []string{"--allow-host", tc.allow}, tc.host); code != tc.want {
			t.Errorf("--allow-host %s, Host %s: got %d, want %d", tc.allow, tc.host, code, tc.want)
		}
	}
}
