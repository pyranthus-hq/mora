package mora

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/pyranthus-hq/mora/internal/companion"
)

// `mora remote expose` (#539) prints the user-controlled tunnel commands that
// publish `mora mcp serve-http` beyond loopback. It executes none of them:
// Tailscale Funnel and Cloudflare tunnel are the operator's network, not Mora's.
// Printing leaves the decision and the undo with the operator, and keeps this
// subcommand runnable on a machine with no tunnel tooling installed.
//
// Remote MCP is meant to leave the loopback boundary (cloud agents), so unlike
// `mora companion expose` this helper does print Funnel and Cloudflare lines.

const (
	schemaRemoteExpose = "mora.remote.expose"
	remoteUsage        = "usage: mora remote <expose>"
	remoteExposeUsage  = "usage: mora remote expose [--port N] [--hostname NAME] [--funnel-port 443|8443|10000] [--json]"

	// defaultFunnelPort is deliberately not 443. `mora companion expose`
	// publishes the phone companion on 443 by default, and a Funnel on the same
	// port silently replaces that mapping and opens it to the internet.
	defaultFunnelPort = 8443

	// funnelCollisionWarning travels with port 443 in both renderings.
	funnelCollisionWarning = "`mora companion expose` also uses port 443 by default; this Funnel replaces any mapping already on that port, and the off command does not restore it"

	quickTunnelSuffix = ".trycloudflare.com"
	// quickTunnelPlaceholder stands in until cloudflared prints the name it was
	// assigned. Like hostnamePlaceholder it is not a valid hostname, so a command
	// that still holds it is refused by serve-http.
	quickTunnelPlaceholder = "<tunnel-hostname>" + quickTunnelSuffix
)

// funnelPorts are the only HTTPS ports Tailscale Funnel publishes.
var funnelPorts = []int{443, 8443, 10000}

// remoteExposePayload is the print-only receipt. Commands are argv slices so a
// caller that wants to run one does not have to unparse a shell line; the human
// branch joins them with shellLine.
//
// Each tunnel forwards a different Host header, so each has its own server
// command. ListenCommand, Hostname, HostnameKnown, AllowHost and FunnelURL
// describe the Funnel; the Cloudflare fields describe the quick tunnel.
type remoteExposePayload struct {
	ListenerPort            int      `json:"listener_port"`
	Backend                 string   `json:"backend"`
	Hostname                string   `json:"hostname"`
	HostnameKnown           bool     `json:"hostname_known"`
	AllowHost               string   `json:"allow_host"`
	ActiveProfiles          int      `json:"active_profiles"`
	ListenCommand           []string `json:"listen_command"`
	FunnelPort              int      `json:"funnel_port"`
	FunnelURL               string   `json:"funnel_url"`
	FunnelCommand           []string `json:"funnel_command"`
	CloudflareCommand       []string `json:"cloudflare_command"`
	CloudflareHostnameKnown bool     `json:"cloudflare_hostname_known"`
	CloudflareListenCommand []string `json:"cloudflare_listen_command"`
	FunnelOffCommand        []string `json:"funnel_off_command"`
	ExecutesNothing         bool     `json:"executes_nothing"`
	Note                    string   `json:"note"`
}

func cmdRemote(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	_ = stderr
	if len(args) == 0 {
		return errors.New(remoteUsage)
	}
	switch args[0] {
	case "expose":
		return cmdRemoteExpose(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("%s (unknown subcommand %q)", remoteUsage, args[0])
	}
}

// buildRemoteExposeCommands is the string-only API: given a loopback port, a
// Funnel port and an optional public hostname, it returns the argv slices an
// operator can paste. It never looks at PATH, never shells out, and never starts
// a listener.
//
// A *.trycloudflare.com hostname fills in the Cloudflare commands; any other
// hostname fills in the Funnel commands. Neither name can arrive through the
// other tunnel, so the other side keeps its placeholder.
func buildRemoteExposeCommands(port, funnelPort int, hostname string) remoteExposePayload {
	node, nodeKnown := hostnamePlaceholder, false
	quick, quickKnown := quickTunnelPlaceholder, false
	switch {
	case hostname == "":
	case strings.HasSuffix(strings.ToLower(hostname), quickTunnelSuffix):
		quick, quickKnown = hostname, true
	default:
		node, nodeKnown = hostname, true
	}
	// Funnel forwards the client's Host header, which omits the port exactly when
	// it is the HTTPS default. --allow-host has to match what arrives.
	authority := node
	if funnelPort != defaultTailnetHTTPSPort {
		authority = node + ":" + strconv.Itoa(funnelPort)
	}
	backend := "http://127.0.0.1:" + strconv.Itoa(port)
	funnelFlag := "--https=" + strconv.Itoa(funnelPort)
	listen := func(allowHost string) []string {
		return []string{
			"mora", "mcp", "serve-http",
			"--port", strconv.Itoa(port),
			"--allow-host", allowHost,
		}
	}
	note := "prints user-controlled tunnel commands only; Mora never starts a tunnel. " +
		"cloudflare_command starts a new quick tunnel, which gets a new hostname; " +
		"do not run it when the tunnel named in cloudflare_listen_command is already running"
	if funnelPort == defaultTailnetHTTPSPort {
		note += ". Warning: " + funnelCollisionWarning
	}
	return remoteExposePayload{
		ListenerPort:  port,
		Backend:       backend + "/mcp",
		Hostname:      node,
		HostnameKnown: nodeKnown,
		AllowHost:     authority,
		ListenCommand: listen(authority),
		FunnelPort:    funnelPort,
		FunnelURL:     "https://" + authority + "/mcp",
		FunnelCommand: []string{
			"tailscale", "funnel", "--bg", funnelFlag, backend,
		},
		CloudflareCommand: []string{
			"cloudflared", "tunnel", "--url", backend,
		},
		CloudflareHostnameKnown: quickKnown,
		CloudflareListenCommand: listen(quick),
		// The port is named so that this removes only the mapping above. A bare
		// `tailscale funnel off` acts on 443, which may be the companion's.
		FunnelOffCommand: []string{
			"tailscale", "funnel", funnelFlag, "off",
		},
		ExecutesNothing: true,
		Note:            note,
	}
}

// checkRemoteHostname applies the listener's own --allow-host rule, then refuses
// a port: the Funnel port is a separate flag, and a quick tunnel has none.
func checkRemoteHostname(hostname string) error {
	if _, err := companion.CheckAllowHost(hostname); err != nil {
		return newCodedError(errCodeUsageUnknownValue, err, "invalid --hostname %q: %v", hostname, err)
	}
	if strings.Contains(hostname, ":") {
		return newCodedError(errCodeUsageUnknownValue, nil,
			"invalid --hostname %q: must be a DNS name without a port (choose the Funnel port with --funnel-port)", hostname)
	}
	return nil
}

func cmdRemoteExpose(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("remote expose", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	port := fs.Int("port", mcpHTTPDefaultPort, "loopback port `mora mcp serve-http` listens on")
	hostname := fs.String("hostname", "", "public hostname your tunnel forwards (e.g. node.tailnet.ts.net or NAME.trycloudflare.com)")
	funnelPort := fs.Int("funnel-port", defaultFunnelPort, "public HTTPS port for Tailscale Funnel: 443, 8443 or 10000")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return errors.New(remoteExposeUsage)
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%s (unexpected argument %q)", remoteExposeUsage, fs.Arg(0))
	}
	if *port <= 0 || *port > 65535 {
		return fmt.Errorf("invalid --port %d: must be between 1 and 65535", *port)
	}
	if !slices.Contains(funnelPorts, *funnelPort) {
		return newCodedError(errCodeUsageUnknownValue, nil,
			"invalid --funnel-port %d: Tailscale Funnel allows only 443, 8443 and 10000", *funnelPort)
	}
	if err := checkRemoteHostname(*hostname); err != nil {
		return err
	}

	// A missing config or profile store is not an error: both loaders return
	// their empty defaults, and the commands still print. Any error here is a
	// store that exists and cannot be read, which must not look like "no
	// profiles yet".
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	store, err := loadAgentsStore(cfg)
	if err != nil {
		return err
	}
	out := buildRemoteExposeCommands(*port, *funnelPort, *hostname)
	out.ActiveProfiles = store.activeCount()

	if *jsonOut {
		return emitReceipt(stdout, schemaRemoteExpose, 1, out)
	}

	fmt.Fprintf(stdout, "backend\t%s\n", out.Backend)
	fmt.Fprintf(stdout, "allow-host\t%s (Tailscale Funnel)\n", out.AllowHost)
	fmt.Fprintf(stdout, "active profiles\t%d\n", out.ActiveProfiles)
	fmt.Fprintln(stdout, "executes\tnothing (this command only prints)")
	fmt.Fprintln(stdout)
	if out.ActiveProfiles == 0 {
		fmt.Fprintln(stdout, "No active agent profiles yet. Create one before serving:")
		fmt.Fprintln(stdout, "  mora agents add <name> --read-scopes <scope>")
		fmt.Fprintln(stdout)
	}
	fmt.Fprintln(stdout, "Choose one tunnel. Each one needs its own server command, because serve-http")
	fmt.Fprintln(stdout, "accepts only the Host header that --allow-host names.")
	fmt.Fprintln(stdout)

	fmt.Fprintln(stdout, "Tailscale Funnel: start the loopback MCP server, then publish it:")
	fmt.Fprintf(stdout, "  %s\n", shellLine(out.ListenCommand))
	fmt.Fprintf(stdout, "  %s\n", shellLine(out.FunnelCommand))
	fmt.Fprintf(stdout, "Agents connect to %s\n", out.FunnelURL)
	if !out.HostnameKnown {
		fmt.Fprintf(stdout, "Replace %s with this node's public name,\n", hostnamePlaceholder)
		fmt.Fprintln(stdout, "or re-run with --hostname NAME and copy the lines verbatim.")
	}
	if out.FunnelPort == defaultTailnetHTTPSPort {
		fmt.Fprintf(stdout, "Warning: %s.\n", funnelCollisionWarning)
	}
	fmt.Fprintln(stdout, "Stop this Funnel:")
	fmt.Fprintf(stdout, "  %s\n", shellLine(out.FunnelOffCommand))
	fmt.Fprintln(stdout)

	if out.CloudflareHostnameKnown {
		// The name belongs to a tunnel that is already running. Printing the
		// cloudflared command here would replace it with one this server refuses.
		fmt.Fprintf(stdout, "Cloudflare quick tunnel: you already have %s.\n", *hostname)
		fmt.Fprintf(stdout, "Keep the quick tunnel running. It must forward to http://127.0.0.1:%d. Start the MCP server:\n", out.ListenerPort)
		fmt.Fprintf(stdout, "  %s\n", shellLine(out.CloudflareListenCommand))
		fmt.Fprintf(stdout, "Agents connect to https://%s/mcp\n", *hostname)
		fmt.Fprintln(stdout, "A new quick tunnel gets a new name. If you start one, restart the MCP server")
		fmt.Fprintln(stdout, "with the new name in --allow-host.")
	} else {
		fmt.Fprintln(stdout, "Cloudflare quick tunnel: start the tunnel first. It prints the")
		fmt.Fprintln(stdout, "https://NAME.trycloudflare.com address it was assigned:")
		fmt.Fprintf(stdout, "  %s\n", shellLine(out.CloudflareCommand))
		fmt.Fprintln(stdout, "Then start the MCP server with that name in --allow-host:")
		fmt.Fprintf(stdout, "  %s\n", shellLine(out.CloudflareListenCommand))
		fmt.Fprintf(stdout, "Replace %s with the assigned name. It changes each\n", quickTunnelPlaceholder)
		fmt.Fprintln(stdout, "time you start a quick tunnel.")
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Mora binds 127.0.0.1 only. Exposure is your tunnel.")
	return nil
}
