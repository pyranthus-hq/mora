package appbundle

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/url"
	"regexp"
	"strconv"
)

func renderInstallStanzas(out io.Writer, apps []string, binary bool) {
	for _, app := range apps {
		fmt.Fprintf(out, "  app %q\n", app)
	}
	if binary {
		fmt.Fprintln(out, `  binary "#{appdir}/Mora.app/Contents/MacOS/mora", target: "mora"`)
	}
}

var fixturePath = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9._-]*\.zip$`)

// GenerateFixtureCask renders synthetic packaging only. It performs no I/O.
// It does not qualify release signing, permissions, connectors, fresh sessions,
// MCP, executable discovery, rollback or publication.
func GenerateFixtureCask(rawURL, sha string) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid fixture URL")
	}
	ip := net.ParseIP(u.Hostname())
	port, portErr := strconv.Atoi(u.Port())
	if u.Scheme != "http" || ip == nil || !ip.IsLoopback() || u.User != nil ||
		portErr != nil || port < 1 || port > 65535 || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || u.RawFragment != "" || u.Opaque != "" ||
		u.RawPath != "" || !fixturePath.MatchString(u.Path) ||
		rawURL != "http://"+net.JoinHostPort(u.Hostname(), u.Port())+u.Path {
		return nil, fmt.Errorf("fixture URL must be a canonical HTTP loopback archive URL with explicit port")
	}
	if !caskSHA256Pattern.MatchString(sha) {
		return nil, fmt.Errorf("fixture SHA-256 must be 64 lowercase hex digits")
	}
	var out bytes.Buffer
	fmt.Fprintln(&out, "# Synthetic packaging only; no release or permission qualification.")
	fmt.Fprintln(&out, `cask "mora" do`)
	fmt.Fprintln(&out, `  version "0.0.0"`)
	fmt.Fprintf(&out, "  sha256 %q\n  url %q\n", sha, rawURL)
	fmt.Fprintln(&out, `  name "Mora synthetic packaging fixture"`)
	renderInstallStanzas(&out, []string{"Mora.app", "Mora Status.app"}, true)
	fmt.Fprintln(&out, "end")
	return out.Bytes(), nil
}
