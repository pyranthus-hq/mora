package mora

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"github.com/pyranthus-hq/mora/internal/atomicio"
	configstore "github.com/pyranthus-hq/mora/internal/config"
	indexstore "github.com/pyranthus-hq/mora/internal/index"
	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memory"
	"github.com/pyranthus-hq/mora/internal/registry"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Config = configstore.Config
type DecisionValidity = memory.DecisionValidity
type Memory = memory.Memory
type CorroboratingRef = memory.CorroboratingRef
type LaterRelatedEvidence = memory.LaterRelatedEvidence
type GmailSegmentEvidence = memory.GmailSegmentEvidence
type Source = memory.Source

// Build info, injected at release time via -ldflags -X. Defaults keep `go run`
// and source builds honest about being unversioned.
var (
	BuildVersion = "dev"
	BuildCommit  = "none"
	BuildDate    = "unknown"
)

// CorroboratingRef is the compact citation a cluster head's "corroborating"
// array carries for one other member of its corroborating-record cluster —
// exactly id/title/source/created_at (Memory's own JSON field names), nothing
// more, so a citation is stable and read_memory'able unchanged (issue #237).

// LaterRelatedEvidence is an honest, read_memory-able warning that retrieval
// found a newer strongly-related record. IndexedAt is the later record's
// validated write clock; records without an honest write clock cannot be used
// as a "later" hint.

// connectorInfo is a static catalog entry describing a user-enableable connector
// type. NeedsAuth marks types that require an OAuth consent moment on enable.
//
// Phase-12 capability + section descriptor (consumed in internal/mora/connectors.go):
//   - Ingesting: true for connectors that persist memories + a SyncStatus, so
//     they belong in the delta-watermark three-state enumeration set (M-2). A
//     future live-passthrough (PostHog/Linear) or on-demand (GitHub) connector
//     would be Ingesting=false and is thus excluded by construction — it can
//     never read "unavailable — sync error".
//   - Rank / Label: the digest section ordering + human label (M-6). Lower Rank
//     leads (and survives budget truncation first); these move the formerly
//     hardcoded sourceDigestRank / digestSourceLabel switch DATA onto the
//     descriptor so an Nth connector is not silently truncated-first or rendered
//     as an ugly title-cased raw provider. connectorDisplay is the single reader.
type connectorInfo = registry.Info

// connectorCatalog is the static, exhaustive catalog of user-enableable connector
// types (D-01 static catalog, D-02 per-type granularity). gmail and calendar are
// separate, independently-toggled rows even though they share one Google OAuth.
// gdrive is intentionally OMITTED (D-03): it is a no-op stub, not user-enableable.
//
// Ingesting/Rank/Label carry the Phase-12 capability + section descriptor (read
// by connectorDisplay / ingestingConnectors in connectors.go). Ranks/labels
// preserve the legacy digest intent: calendar=(0,"Calendar"), imessage=(1,
// "Texts"), gmail=(2,"Emails"); filesystem gets a real rank (3) + clean label
// ("Files") rather than the old default-rank-3 / title-cased fallback.
var connectorCatalog = registry.Entries()

// catalogRow is the per-type view emitted by `connectors list`. Enabled joins the
// static catalog against the user's sources.json consent state.
type catalogRow struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	NeedsAuth bool   `json:"needs_auth"`
}

type jsonRPCRequest = mcppkg.Request

type jsonRPCResponse = mcppkg.Response

func Run(ctx context.Context, args []string, stdout, stderr io.Writer, stdin io.Reader) (err error) {
	// A verb that reports flag.ErrHelp (`mora read --help`, `mora hook install -h`)
	// prints that verb's lines of the usage text and succeeds, instead of failing
	// with "flag: help requested".
	defer func() {
		if err != nil && len(args) > 0 && errors.Is(err, flag.ErrHelp) {
			printVerbHelp(stdout, args)
			err = nil
		}
	}()
	if len(args) == 0 {
		printUsage(stdout)
		return nil
	}
	cmd := args[0]
	switch cmd {
	case "hone":
		return cmdHone(ctx, args[1:], stdout, stderr)
	case "init":
		return cmdInit(ctx, args[1:], stdout, stderr, stdin)
	case "setup":
		return cmdSetup(ctx, args[1:], stdout, stderr, stdin)
	case "write":
		return cmdWrite(ctx, args[1:], stdout, stderr, stdin)
	case "read":
		return cmdRead(ctx, args[1:], stdout, stderr)
	case "handoff":
		return cmdHandoffCLI(ctx, args[1:], stdout, stderr, stdin)
	case "list":
		return cmdList(ctx, args[1:], stdout, stderr)
	case "search":
		return cmdSearch(ctx, args[1:], stdout, stderr)
	case "entities":
		return cmdEntities(ctx, args[1:], stdout, stderr)
	case "graph":
		return cmdGraph(ctx, args[1:], stdout, stderr)
	case "delete":
		return cmdDelete(ctx, args[1:], stdout, stderr)
	case "undo":
		return cmdUndo(ctx, args[1:], stdout, stderr)
	case "confirm":
		return cmdConfirm(ctx, args[1:], stdout, stderr, stdin)
	case "review":
		return cmdReview(ctx, args[1:], stdout, stderr, stdin)
	case "forget":
		return cmdForget(ctx, args[1:], stdout, stderr)
	case "retention":
		return cmdRetention(ctx, args[1:], stdout, stderr)
	case "unforget":
		return cmdUnforget(ctx, args[1:], stdout, stderr)
	case "merge":
		return cmdMerge(ctx, args[1:], stdout, stderr)
	case "teach":
		return cmdTeach(ctx, args[1:], stdout, stderr)
	case "friction":
		return cmdFriction(ctx, args[1:], stdout, stderr, stdin)
	case "context":
		return cmdContext(ctx, args[1:], stdout, stderr)
	case "index":
		return cmdIndex(ctx, args[1:], stdout, stderr, stdin)
	case "tasks":
		return cmdTasks(ctx, args[1:], stdout, stderr)
	case "pulse":
		return cmdPulse(ctx, args[1:], stdout, stderr)
	case "lint":
		return cmdLint(ctx, args[1:], stdout, stderr)
	case "capabilities":
		return cmdCapabilities(ctx, args[1:], stdout, stderr)
	case "backup":
		return cmdBackup(ctx, args[1:], stdout, stderr)
	case "doctor":
		return cmdDoctor(ctx, args[1:], stdout, stderr)
	case "config":
		return cmdConfig(ctx, args[1:], stdout, stderr)
	case "schedule":
		return cmdSchedule(ctx, args[1:], stdout, stderr)
	case "sources":
		return cmdSources(ctx, args[1:], stdout, stderr)
	case "connectors":
		return cmdConnectors(ctx, args[1:], stdout, stderr, stdin)
	case "ingest":
		return cmdIngest(ctx, args[1:], stdout, stderr)
	case "connect":
		return cmdConnect(ctx, args[1:], stdout, stderr)
	case "sync":
		return cmdSync(ctx, args[1:], stdout, stderr)
	case "share":
		return cmdShare(ctx, args[1:], stdout, stderr, stdin)
	case "eywa":
		return cmdEywa(ctx, args[1:], stdout, stderr, stdin)
	case "reingest":
		return cmdReingest(ctx, args[1:], stdout, stderr)
	case "think":
		return cmdThink(ctx, args[1:], stdout, stderr)
	case "brief":
		return cmdBrief(ctx, args[1:], stdout, stderr)
	case "prep":
		fmt.Fprintln(stderr, "mora prep was removed (#137): use 'mora brief --event-id <id>' — same engine as MCP meeting_prep")
		return errors.New("usage: mora brief --event-id <id>")
	case "usage":
		return cmdUsage(ctx, args[1:], stdout, stderr)
	case "disconnect":
		return cmdDisconnect(ctx, args[1:], stdout, stderr)
	case "mcp":
		return cmdMCP(ctx, args[1:], stdout, stderr, stdin)
	case "agents":
		return cmdAgents(ctx, args[1:], stdout, stderr)
	case "remote":
		return cmdRemote(ctx, args[1:], stdout, stderr)
	case "serve":
		return cmdServe(ctx, args[1:], stdout, stderr)
	case "integrations":
		return cmdIntegrations(ctx, args[1:], stdout)
	case "hook":
		return cmdHook(ctx, args[1:], stdout, stderr, stdin)
	case "project":
		return cmdProject(ctx, args[1:], stdout, stderr)
	case "given":
		return cmdGiven(ctx, args[1:], stdout)
	case "status":
		return cmdStatus(ctx, args[1:], stdout, stderr)
	case "rules":
		return cmdRules(ctx, args[1:], stdout, stderr, stdin)
	case "check":
		return cmdCheck(ctx, args[1:], stdout, stderr)
	case "loop":
		return cmdLoop(ctx, args[1:], stdout, stderr)
	case "upgrade":
		return cmdUpgrade(ctx, args[1:], stdout, stderr)
	case "companion":
		return cmdCompanion(ctx, args[1:], stdout, stderr)
	case "version", "--version", "-v":
		return cmdVersion(ctx, args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return nil
	default:
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func cmdVersion(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return newMoraError(errCodeUsageUnknownFlag, "usage", err, "%v", err)
	}
	if fs.NArg() != 0 {
		return newMoraError(errCodeUsageUnknownValue, "usage", nil, "unexpected argument %q", fs.Arg(0))
	}
	if *jsonOut {
		return emitReceipt(stdout, "mora.version", 1, struct {
			Version   string `json:"version"`
			Commit    string `json:"commit"`
			Built     string `json:"built"`
			GoVersion string `json:"go_version"`
			OS        string `json:"os"`
			Arch      string `json:"arch"`
		}{
			Version:   BuildVersion,
			Commit:    BuildCommit,
			Built:     BuildDate,
			GoVersion: runtime.Version(),
			OS:        runtime.GOOS,
			Arch:      runtime.GOARCH,
		})
	}
	fmt.Fprintf(stdout, "mora %s\n", BuildVersion)
	fmt.Fprintf(stdout, "  commit: %s\n", BuildCommit)
	fmt.Fprintf(stdout, "  built:  %s\n", BuildDate)
	fmt.Fprintf(stdout, "  go:     %s %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	return nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `mora — local memory utility

USAGE: mora <command> [flags]   (every command, grouped by what you want to do)

GET STARTED AND CHECK HEALTH:
  mora init --vault ~/vault/mora
  mora setup agent-instructions install|remove CLAUDE.md|AGENTS.md
  mora setup --plan                # read-only verified-onboarding foundation plan
  mora setup status --json         # machine-readable foundation status
  mora status                      # one screen: this folder, vault and index health, notes waiting for review, what was last given to an agent
  mora status --json               # the same, machine-readable
  mora status --web [--port 7781]  # the same as a read-only page on 127.0.0.1 only (Windows/Linux counterpart of the macOS menu bar app)
  mora doctor                      # health checks, incl. per-source freshness (HEALTH-01)
  mora doctor --json               # machine-readable evidence, diagnosis, and repair plan
  mora doctor --repair --dry-run --json # preview exact safe repair mutations
  mora doctor --repair --yes --json     # approve, apply, and verify safe repairs
  mora doctor --pulse              # freshness-only check: exit 2 + a native toast when any source is unhealthy, exit 0 when all fresh
  mora doctor --pulse --json       # --pulse combined with --json emits ONLY the sources array (no banner text)
  mora version

SAVE, FIND AND READ NOTES:
  mora write --scope project:acme --type decision --title "OAuth" --text "..."
  mora handoff [show|list|write]   # carry work between sessions (write --mine = owner-confirmed)
  mora search "OAuth status" --scope project:acme --json
  mora entities                  # the people/projects/topics across your memory
  mora entities "Sam" --json       # what's known about one entity
  mora graph                       # visual map of the entity graph (top people + topics)
  mora graph "Sam"                 # expand one entity: connections, edges, evidence
  mora read <id> --json
  mora list --scope project:acme --json
  mora delete <id> --yes
  mora context --scope project:acme --query "auth" --budget 6000 --json
  mora think "what did Sam decide about the launch" --json   # cited evidence + gap analysis
  mora brief --event-id <id>       # cited unfinished-business brief for one calendar event
  mora brief correct --memory-id <id> --attendee <identity> --confirm
  mora brief                       # the latest what-changed/what-matters brief (session-start default; local-only)
  mora brief --envelope --json     # add a synthesis prompt / emit structured {generated, body}
  mora index rebuild
  mora tasks sync --write
  mora tasks add "Reply to Sam about the launch" --pri P0   # capture an open loop (name first, then flags)
  mora tasks list --json                                    # the current live tasks
  mora tasks done "Set up Mora"    # mark a live task complete so it stops resurfacing as stale
  mora pulse --write --digest
  mora reingest [--full]           # re-fetch + rewrite memories with latest metadata, rebuild graph

REVIEW WHAT AGENTS SAVED AND RECEIVED:
  mora confirm <memory-id> | --list   # keep a tentative agent write (confirm --list shows them)
  mora review --list [--json]      # list every agent note that waits for you: saved (tentative) and held
  mora review                      # keep or reject each one; in your own terminal only
  mora undo <memory-id> [--force]  # remove an agent-written memory; refuses others without --force (log: <vault>/agent-writes.log)
  mora project bind --scope project:acme .   # make a folder belong to a project; also: project which|list|unbind
  mora given [--limit N] [--json]  # what Mora handed to your agents lately, with each note's title

CORRECT AND TEACH:
  mora teach identity list         # review typed identity proposals and affected memories
  mora teach commitment wrong-direction --memory-id <id> --direction owed_by_self --yes
  mora teach memory correct --id <id> --title "Corrected" --text "..." --yes
  mora teach history --memory-id <id>
  mora teach undo <ledger-id>      # reverse a commitment or authored-memory decision

CONNECT YOUR SOURCES:
  mora sources add filesystem --name docs --path ~/Documents --scope personal
  mora ingest run --source docs
  mora connectors list|enable <type>|disable <type>
  mora connect google              # sign in with Google in your browser, then backfill Gmail + Calendar (last 90 days)
  mora connect google --since-days 365   # widen the gmail backfill window
  mora connect github             # sync issues from the Mora + productivity repositories as read-only evidence
  mora connect github --repo owner/repo  # replace the default repository allowlist (repeatable)
  mora connect eywa --endpoint <mcp-url> --token-url <url> --client-id <id>   # company memory: pull governed facts (secret from MORA_EYWA_CLIENT_SECRET)
  mora connect imessage            # macOS: enable iMessage, check Full Disk Access, then backfill
  mora connect imessage --since-days 365   # widen the iMessage backlog window (negative = all-time)
  mora connect imessage --chat-guid 'imessage_chat/<id>'   # copy only this chat (repeat for more; the ID is on its record)
  mora connect imessage --all-chats        # copy every chat again
  mora connect filesystem ~/Documents      # add + enable + index a folder in one step (one-shot of: sources add + ingest run)
  mora sync status
  mora sync google
  mora sync github                # refresh enabled GitHub issue sources (read-only)
  mora sync eywa                  # pull new and replaced company-memory facts (read-only records)
  mora sync filesystem            # re-index enabled filesystem sources
  mora sync imessage               # macOS: read local Messages (read-only) into memories
  mora sync applecalendar          # macOS: re-read local Apple Calendar (read-only) into memories
  mora disconnect google

SHARE:
  mora share init acme --scope project:acme --recipient age1... --remote <PRIVATE git URL>   # publish a scope, always encrypted
  mora share fingerprint           # publisher: give this bucket-share fingerprint through a separate trusted channel
  mora share push acme             # preview exactly what leaves, then publish
  mora share subscribe neil --remote <URL>   # read someone's share beside your vault (never merged into it)
  mora eywa push enable            # opt in to pushing authored memories (off by default)
  mora eywa push --scope project:acme   # preview, confirm, then send as governed agent updates
  mora eywa status                 # re-check whether pushed updates were admitted, in review, or held

AGENTS, HOOKS AND SERVERS:
  mora mcp serve
  mora mcp serve-http              # profile-bound Streamable HTTP MCP on 127.0.0.1 (tunnel separately)
  mora remote expose               # print tunnel commands; executes none
  mora friction help               # record, recover, recall and review project friction
  mora hone --help                 # evaluate immutable demo skills; run/show only, human review required
  mora mcp proposals list          # list writes staged by propose-mode MCP clients
  mora mcp proposals show <id>     # inspect full staged content before approving
  mora mcp proposals approve <id>...  # publish staged writes (one rebuild per call)
  mora mcp proposals recover <id>  # finish a decision a crash left half done (--retry | --close if asked)
  mora serve http                  # loopback HTTP for sandboxed AI browsers (Aside); token in ~/.config/mora/http.json
  mora serve http install          # run it as an auto-restarting background service (launchd/systemd); also: uninstall|status
  mora companion pair              # pair a phone: prints a QR-able payload with a one-time code
  mora companion list|status       # the paired devices, and whether a pairing window is open
  mora companion revoke <id>       # end one device's access
  mora companion serve             # the narrow loopback listener a paired phone reads (Today/context/health only)
  mora hook install|uninstall|status   # Claude Code hooks
  mora hook install --client antigravity [--hooks-file PATH]   # Antigravity hooks in ~/.gemini/config/hooks.json (also: uninstall|status)
  mora hook install --pre-tool     # opt in to Bash warnings from approved rules (see mora rules)
  mora rules add --template compound-cd
  mora rules approve <id> --mode warn|shadow [--holdout]   # in your own terminal only
  mora rules test <id> -- <command>
  mora rules list [--json]
  mora rules off <id>
  mora rules compile
  mora rules grant <id> --to SCOPE --as NAME --key PATH   # sign a rule for a wider scope, in your own terminal only
  mora rules verify <grant-file> [--signers PATH] [--scope SCOPE]
  mora rules import <grant-file> --scope SCOPE [--signers PATH]
  mora check [--since 30d] [--json]   # read-only count of rejected or interrupted commands

SETTINGS AND UPKEEP:
  mora schedule install pulse-daily
  mora schedule install doctor-pulse   # daily 09:00 freshness alarm (after the 08:00 brief)
  mora config context large        # context profile: small | default | large (budget + snippet density)
  mora config mmr on               # diversity-aware rerank of hybrid results (needs embedder=ollama)
  mora config mcp-write-policy propose   # tentative | open | propose | readonly for MCP mutations
  mora usage report
  mora usage off|on
  mora upgrade                     # manually self-update to the latest release
  mora upgrade --check             # check + cache published stable release availability
  mora upgrade --policy auto|notify|off
  mora upgrade --status [--json]   # cached policy/check/notification status; no network`)
}

// confirmVaultRepointFn is the repoint-confirmation gate cmdInit calls. It is a
// package var (defaulting to confirmVaultRepoint) only so tests can drive the
// confirmed and declined branches end-to-end — confirmVaultRepoint refuses
// non-interactively by design, so the real user-facing repoint flow is otherwise
// untestable without a TTY. Production never reassigns it.
var confirmVaultRepointFn = confirmVaultRepoint

// flagsFirst reorders args so flag tokens precede positionals, so `mora read <id>
// --json` works like `mora read --json <id>` (Go's flag package otherwise stops
// parsing at the first positional). Safe ONLY for commands whose flags are all
// boolean (read/delete) — a value-taking flag's value would be misread as a positional.
func flagsFirst(args []string) []string {
	var flags, pos []string
	for _, a := range args {
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

// briefResult is the small typed object `mora brief --json` emits — byte-clean
// (ANSI never reaches --json), mirroring resolveBrief's (body, generated) return.
type briefResult struct {
	Generated bool   `json:"generated"`
	Body      string `json:"body"`
	// SharedCorpora points at subscribed shares the brief does not summarize;
	// absent with no subscriptions.
	SharedCorpora *sharedCorporaPointer `json:"shared_corpora,omitempty"`
	// ReviewNotice says agent notes wait for review; absent when none do.
	ReviewNotice string `json:"review_notice,omitempty"`
}

// briefDigest factors the resolveBrief GENERATE semantics so the CLI envelope
// path and the MCP `brief` tool share ONE definition of "build a non-empty brief
// digest": a DELTA preview first (advance forced false — strictly read-only,
// never mutates the Phase-12 watermark), and when the delta surfaces ZERO items
// (the scheduled --advance job already consumed today's delta) a re-build in the
// fixed briefFallbackWindowHours WINDOW so a session-start brief is never useless.
// Both builds pass advance:false, so neither syncs nor advances the watermark
// (D16-2 / SC#4). It is the Digest sibling of resolveBrief's rendered-string path.
func briefDigest(cfg Config, now time.Time, perSourceCap int) (Digest, error) {
	d, err := buildDigest(cfg, now, briefOpts{advance: false, perSourceCap: perSourceCap})
	if err != nil {
		return Digest{}, err
	}
	if briefSurfacedItemCount(d) == 0 {
		fallback, fallbackErr := buildDigest(cfg, now, briefOpts{advance: false, sinceHours: briefFallbackWindowHours, perSourceCap: perSourceCap})
		if fallbackErr != nil {
			return Digest{}, fallbackErr
		}
		d = preserveBriefFallbackEmptyExplanation(d, fallback)
	}
	return d, nil
}

// briefClock is the wall clock the session-start brief surfaces (the `mora brief`
// CLI and the MCP `brief` tool) resolve freshness against. It is a var so the
// CLI/MCP wiring tests can pin "now" to the SAME fixed instant they date a seeded
// brief file with — otherwise a file dated on a fixed day silently goes stale in
// real time and the surface REGENERATES instead of reading it verbatim (the
// 2026-06-08-pinned brief tests that failed once the calendar rolled past it).
// Production never reassigns it; the resolver itself already takes now as a param.
var briefClock = time.Now

// producerClock is the injectable now for producer chokepoint stamps (Packet E /
// HEALTH-11). Kept out of producer.go so that file never references time.Now
// (Landmine 5 / the determinism grep). Production never reassigns it; tests do.
var producerClock = time.Now

// cmdBrief is the `mora brief` session-start command (SC#1): it prints the LOCAL
// latest-or-generated brief via resolveBrief (D16-1) — zero network, never
// advances the watermark (D16-2/SC#4). Flags mirror the other surfaces: --json
// emits the typed briefResult (byte-clean), --envelope appends the model-free
// synthesis_prompt after the body.
//
// Styling rule (the load-bearing correctness point): resolveBrief returns a
// VERBATIM persisted file when generated==false (read straight off disk) and a
// freshly RENDERED digest when generated==true. We apply styleDigestTTY ONLY to
// the freshly-generated body — re-skinning a persisted file would double-process
// it. styleDigestTTY is byte-identical off-TTY, so piped/redirected output and
// the test harness see raw Markdown either way; the skin only appears on a real
// terminal for a freshly-generated brief.
func cmdBrief(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "correct" {
		return cmdBriefCorrect(ctx, args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("brief", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit a byte-clean JSON result")
	envelope := fs.Bool("envelope", false, "append a model-free synthesis prompt")
	eventID := fs.String("event-id", "", "assemble a cited unfinished-business brief for this calendar memory id")
	at := fs.String("at", "", "override 'now' (RFC3339) for deterministic event-brief assembly")
	entity := fs.String("entity", "", "filter to memories referencing one person (name or email/handle); preview-only")
	scope := fs.String("scope", "", "filter to one memory scope/namespace (e.g. project:acme); preview-only")
	sinceDays := fs.Int("since-days", 0, "only memories created in the last N days; preview-only (negative = no filter)")
	fresh := fs.Bool("fresh", false, "regenerate from the live vault now, bypassing today's cached brief (read-only; never advances the watermark)")
	project := fs.Bool("project", false, "print the owner rules of the project bound to DIR (default: the current folder)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if *project {
		if *envelope || *eventID != "" || *at != "" || *entity != "" || *scope != "" || *sinceDays != 0 || *fresh || fs.NArg() > 1 {
			return errors.New("usage: mora brief --project [--json] [DIR]")
		}
		dir := "."
		if fs.NArg() == 1 {
			dir = fs.Arg(0)
		}
		return cmdBriefProject(cfg, dir, *jsonOut, stdout)
	}
	now := briefClock()
	if *at != "" {
		parsed, perr := time.Parse(time.RFC3339, *at)
		if perr != nil {
			return fmt.Errorf("invalid --at %q (want RFC3339): %w", *at, perr)
		}
		now = parsed
	}
	if *eventID != "" {
		if *entity != "" || *scope != "" || *sinceDays != 0 || *fresh || *envelope {
			return errors.New("--event-id cannot be combined with --entity, --scope, --since-days, --fresh, or --envelope")
		}
		brief, berr := buildEventMeetingBrief(ctx, cfg, *eventID, now, 0, meetingBriefDefaultPerGuest)
		if berr != nil {
			return humanizeIndexBusy(berr)
		}
		logUsage(cfg, usageEvent{Tool: "brief", Results: meetingBriefLineCount(brief)})
		if *jsonOut {
			return emitReceipt(stdout, "mora.brief", 1, brief)
		}
		return renderMeetingBrief(stdout, brief)
	}
	if *at != "" {
		return errors.New("--at requires --event-id")
	}

	// A filtered brief is preview-only and BYPASSES the persisted cache (§3); the
	// entity is resolved eagerly here so buildDigest stays DB-free, with a hard
	// error on no-match/ambiguity rather than a silently-empty brief.
	opts := briefOpts{scope: *scope, sinceDays: clampSinceDays(*sinceDays), forceRegen: *fresh}
	if *entity != "" {
		idSet, rerr := resolveEntityFilter(ctx, cfg, *entity)
		if rerr != nil {
			return rerr
		}
		opts.entityIDSet = idSet
	}

	body, generated, err := resolveBrief(cfg, now, opts)
	if err != nil {
		return err
	}
	logUsage(cfg, usageEvent{Tool: "brief"})
	// The pointer is added at render time, never written into the persisted
	// brief artifact, so a cached brief stays exactly what was generated.
	shared := sharedCorporaPointerFor(cfg)
	notice := reviewNotice(ctx, cfg)
	if *jsonOut {
		// Byte-clean structured result; --envelope has no effect on --json (the
		// envelope is a human-stdout addition, like pulse --digest --envelope).
		return emitReceipt(stdout, "mora.brief", 1, briefResult{Generated: generated, Body: body, SharedCorpora: shared, ReviewNotice: notice})
	}
	if generated {
		// Freshly generated: apply the TTY skin (off-TTY this is a no-op, byte-clean).
		body = styleDigestTTY(body, newStyler(stdout, false))
	}
	fmt.Fprintln(stdout, body)
	printSharedCorporaPointer(stdout, shared, "this brief")
	if notice != "" {
		fmt.Fprintln(stdout, notice)
	}
	if *envelope {
		// Build the brief digest the SAME way the body was generated so the
		// synthesis_prompt cites the SAME items. A filtered brief uses the
		// filter-aware factory; the unfiltered envelope is byte-unchanged.
		// Model-free + read-only: only digestSynthesisPrompt runs (no model/network,
		// no watermark mutation — both builders force advance:false).
		var d Digest
		var derr error
		if opts.filtered() {
			d, derr = filteredBriefDigest(cfg, now, opts)
		} else {
			d, derr = briefDigest(cfg, now, 0)
		}
		if derr != nil {
			return derr
		}
		fmt.Fprintln(stdout, digestSynthesisPrompt(d.Urgent, d.Sections, buildSourceStates(cfg, d)))
	}
	return nil
}

// legacyPulseDailyInvocation recognizes the exact command line written by Mora
// versions that installed pulse-daily before the durable schedule wrapper. An
// upgraded binary can therefore repair already-installed launchd, cron, and
// Task Scheduler entries at runtime; users do not need to reinstall before the
// once-per-day gate becomes effective. The wrapper's inner pulse includes
// --loop/--loop-run and cannot recurse through this compatibility bridge.
func legacyPulseDailyInvocation(args []string) bool {
	want := [...]string{"--write", "--digest", "--advance", "--sync", "--brief-file", "--notify"}
	if len(args) != len(want) {
		return false
	}
	for i := range want {
		if args[i] != want[i] {
			return false
		}
	}
	return true
}

func cmdPulse(ctx context.Context, args []string, stdout, stderr io.Writer) (err error) {
	fs := flag.NewFlagSet("pulse", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit JSON")
	write := fs.Bool("write", false, "write")
	digest := fs.Bool("digest", false, "digest")
	// --since-hours (SC#2): the explicit ad-hoc window. A positive value renders
	// the plain last-N-hours brief and NEVER advances the watermark (the window
	// path is watermark-independent by construction).
	sinceHours := fs.Int("since-hours", 0, "render the explicit last-N-hours window (ad-hoc; never advances the watermark)")
	// --advance (D-02/SC#4): default-OFF on every surface. The watermark advances
	// ONLY when this is passed — the scheduled pulse-daily job is the sole caller.
	// An explicit --since-hours run never advances regardless.
	advance := fs.Bool("advance", false, "commit the delta watermark (the only surface that advances it; default preview)")
	// --loop/--loop-run bind an advancing pulse to the durable run that authorized
	// it. Official advancing callers (the daily-brief skill and pulse-daily
	// scheduler wrapper) always pass both. The pair starts an active heartbeat and
	// is owner-fenced again immediately before the watermark commit, so a reaped or
	// superseded process cannot continue its non-idempotent effect.
	loopID := fs.String("loop", "", "durable loop id authorizing this advancing pulse")
	loopRunID := fs.String("loop-run", "", "durable loop run id authorizing this advancing pulse")
	// --sync (D13-4): refresh enabled sources BEFORE building the digest, so the
	// brief reflects current data. Default OFF — ad-hoc pulse never touches the
	// network; the scheduled pulse-daily job is the sole caller that opts in. A sync
	// error is NEVER fatal (honest-but-don't-abort): the failed source surfaces as
	// stale/unavailable via the existing three-state, a partial honest brief beats
	// no brief.
	syncFirst := fs.Bool("sync", false, "refresh enabled sources before building the digest (sync-first; the scheduled job sets this)")
	// --brief-file (D13-5): persist the rendered digest as a dated vault artifact
	// (briefs/<date>-brief.md). Default OFF for ad-hoc pulse; the scheduled job sets
	// it. A persist error is non-fatal — the brief still prints.
	briefFile := fs.Bool("brief-file", false, "persist the digest as a dated vault artifact (briefs/<date>-brief.md); the scheduled job sets this")
	// --notify (D13-5): post a best-effort macOS toast pointing at the persisted
	// brief. Default OFF; only fires when a brief was actually persisted; the toast
	// itself is GOOS/env-gated + best-effort in notify.go.
	notify := fs.Bool("notify", false, "post a macOS notification pointing at the persisted brief (the scheduled job sets this)")
	// --envelope (15-02/SC#1): preview-only, read-only opt-in. When set, AFTER the
	// existing rendered brief prints, append the synthesis_prompt (the grounded,
	// cited instruction the agent runs with its OWN model — Mora makes no model
	// call, SC#2). Default OFF: plain `pulse --digest` stdout is byte-unchanged. It
	// NEVER touches briefOpts/--advance/the watermark and does NOT gate the
	// brief-file/notify artifact — it is an interactive stdout addition only.
	envelope := fs.Bool("envelope", false, "also emit a synthesis_prompt for the agent to compose a grounded, cited brief over the digest items (default off; Mora makes no model call)")
	// --source: preview-only per-connector rundown ("just my texts this week").
	// Family or instance key (imessage | gmail | gmail:work | …). Never combined
	// with --advance (a filtered advance would mark unseen sources read).
	srcFilter := fs.String("source", "", "filter the digest to one connector (imessage|gmail|calendar|applecalendar or gmail:<account>); preview-only")
	// --entity/--scope/--since-days: the three preview-only content filters (same as
	// `mora brief`), orthogonal to --source. Never combined with --advance (the
	// hoisted buildDeltaDigest guard rejects a filtered advance).
	entityFilter := fs.String("entity", "", "filter the digest to memories referencing one person (name or email/handle); preview-only")
	scopeFilter := fs.String("scope", "", "filter the digest to one memory scope/namespace (e.g. project:acme); preview-only")
	sinceDays := fs.Int("since-days", 0, "additional look-back: only memories created in the last N days; preview-only (negative = no filter)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sourceFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "source" {
			sourceFlagSet = true
		}
	})
	if sourceFlagSet {
		if _, filterErr := parseSearchFilters(map[string]any{"source": *srcFilter}, time.Time{}); filterErr != nil {
			return filterErr
		}
	}
	if (*loopID == "") != (*loopRunID == "") {
		return errors.New("mora pulse: --loop and --loop-run must be passed together")
	}
	if *loopID != "" && (!*advance || *sinceHours > 0) {
		return errors.New("mora pulse: --loop/--loop-run are only valid for a delta --advance run")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if legacyPulseDailyInvocation(args) {
		return runScheduledPulseDaily(ctx, cfg, stdout, stderr)
	}
	// One clock: compute now ONCE through the shared brief-surface seam and thread
	// the SAME value into buildDigest and the
	// persist/notify step (Task 2) so the digest, the dated artifact path, and any
	// watermark all agree on the logical day (D13-3, determinism).
	now := briefClock()
	if *loopID != "" {
		if err := heartbeatLoopRun(cfg, *loopID, *loopRunID, loopClock()); err != nil {
			return fmt.Errorf("advancing pulse loop fence: %w", err)
		}
		stopHeartbeat := startLoopHeartbeat(cfg, *loopID, *loopRunID)
		defer stopHeartbeat()
	}
	// The machine path reports source health from the SAME captured clock and
	// returns before any watermark or digest work. It sits below the clock seam
	// so `now := briefClock()` stays immediately followed by the loop-fence
	// check — the contiguous `surface/direct-wall-clock` mutation anchor in
	// scripts/eval/exam-mutation-matrix.sh, and one captured clock per
	// TestExamSurfaceClockGuard.
	if *jsonOut {
		return emitReceipt(stdout, "mora.pulse", 1, struct {
			Sources []sourceHealth `json:"sources"`
		}{Sources: sourceHealthAll(cfg, now)})
	}
	// pulse-daily producer chokepoint (HEALTH-11): --advance is the scheduled job's
	// unique watermark-commit surface (D-02) and thus the reliable pulse-daily proxy
	// (E2b). An ad-hoc preview pulse never advances, so it never stamps this producer.
	if *advance {
		defer stampChokepoint(cfg, stdout, args, "pulse-daily", now, &err)
	}
	added, err := syncTasks(cfg, *write)
	if err != nil {
		return err
	}
	stale, err := staleTasks(cfg, 3)
	if err != nil {
		return err
	}
	line := fmt.Sprintf("- [%s] pulse | tasks_added:%d | stale:%d\n", now.Format(time.RFC3339), added, len(stale))
	if *write {
		if err := atomicio.AppendFile(filepath.Join(cfg.VaultDir, "log.md"), line); err != nil {
			return err
		}
	}
	if *digest {
		// Map the flags to briefOpts (D-02/SC#2/SC#4):
		//   - sinceHours>0 selects the explicit ad-hoc window — it NEVER advances
		//     the watermark regardless of --advance (the window path is watermark-
		//     independent), so we force advance=false there.
		//   - otherwise DELTA mode (the scheduled default); advance is opt-in via
		//     --advance, the ONLY surface that commits the watermark.
		opts := briefOpts{sinceHours: *sinceHours, source: *srcFilter, scope: *scopeFilter, sinceDays: clampSinceDays(*sinceDays)}
		if *entityFilter != "" {
			idSet, rerr := resolveEntityFilter(ctx, cfg, *entityFilter)
			if rerr != nil {
				return rerr
			}
			opts.entityIDSet = idSet
		}
		if *sinceHours <= 0 {
			opts.advance = *advance
			// Sync-first (D13-4): in DELTA mode only, when --sync is set, refresh the
			// enabled sources BEFORE building so the digest reflects current data. We
			// run the SAME backfills `mora sync` runs, in cmdSync's order (google then
			// imessage). Their errors are CAPTURED but NEVER returned — the backfill
			// already records the failure into SyncStatus, where classifyState renders
			// the source as stale/unavailable in the brief. Aborting here would defeat
			// the point: a partial honest brief beats no brief (T-13-09/T-13-12). An
			// explicit --since-hours window is ad-hoc and is intentionally not synced.
			if *syncFirst {
				_, syncErr := sourceRunCoordinatorFn(ctx, sourceRunRequest{
					Config: cfg, Selector: *srcFilter, Filtered: sourceFlagSet, Output: stdout,
				})
				if syncErr != nil {
					warnf(stdout, "source sync incomplete; the brief reflects last good data (run `mora sync status`): %v", syncErr)
				}
			}
		}
		// The --advance path (the scheduled pulse-daily job) runs the whole
		// build→budget→persist→commit as ONE locked transaction in advanceBrief, so the
		// watermark advances ONLY over items that survive the byte budget and rendered
		// into the persisted brief — never the pre-truncation cap (issue #62 defect 1).
		// Every preview/window surface stays the pure buildDigest read path.
		var d Digest
		renderBudget := defaultContextTokens * charsPerToken
		artifactPath := ""
		persisted := false
		if opts.advance {
			// Budget stdout, the artifact, and the commit at the SAME persist budget so
			// all three agree on exactly which items were shown.
			budgetChars := contextDefaultTokens(cfg) * charsPerToken
			var bd Digest
			var path string
			advance := func() error {
				var aerr error
				bd, path, aerr = advanceBrief(cfg, now, opts, budgetChars, *briefFile)
				return aerr
			}
			var aerr error
			if *loopID != "" {
				// Hold the loop's OS guard across the ENTIRE non-idempotent
				// build/persist/watermark transaction. A suspended holder cannot be
				// reaped between an owner check and the effect it authorized.
				aerr = withLoopRunEffectAt(cfg, *loopID, *loopRunID, now, advance)
			} else {
				aerr = advance()
			}
			if aerr != nil {
				return aerr
			}
			d, renderBudget, artifactPath, persisted = bd, budgetChars, path, *briefFile
		} else {
			bd, derr := buildDigest(cfg, now, opts)
			if derr != nil {
				return derr
			}
			d = bd
		}
		// renderDigest is the data path (also what the MCP `digest` tool returns,
		// byte-identical). styleDigestTTY is a TTY-only presentation skin on top;
		// pipes, redirects, and the MCP transport get the raw Markdown unchanged. When
		// d is already budgeted (the --advance path) renderDigest is idempotent.
		out := renderDigest(d, renderBudget)
		out = styleDigestTTY(out, newStyler(stdout, false))
		fmt.Fprintln(stdout, out)
		// --envelope (15-02): preview-only append AFTER the brief — the prompt cites
		// the SAME rendered items (d.Sections). Model-free: digestSynthesisPrompt is a
		// pure string builder — Mora makes no model/network call (SC#2).
		if *envelope {
			fmt.Fprintln(stdout, digestSynthesisPrompt(d.Urgent, d.Sections, buildSourceStates(cfg, d)))
		}
		// Persist the PREVIEW path's artifact here (the --advance path already persisted
		// under the lock). A write error is non-fatal for a preview — the brief already
		// printed; a partial honest brief beats no brief (T-13-12).
		if *briefFile && !persisted {
			path, werr := writeBriefArtifact(cfg, d, now)
			if werr != nil {
				warnf(stdout, "could not persist the brief artifact: %v", werr)
			} else {
				artifactPath = path
			}
		}
		// Notify is the LAST step and best-effort: only fires when a brief was actually
		// persisted (we have a path to point at); notifyBriefFn is GOOS/env-gated and
		// swallows its own error. When the brief has an Urgent shelf, enrich the toast
		// with its top item so the deadline is visible without opening the brief (#62).
		if *briefFile && *notify && artifactPath != "" {
			var top *urgentNote
			if len(d.Urgent) > 0 {
				top = &urgentNote{subtitle: d.Urgent[0].Title, body: d.Urgent[0].Snippet}
			}
			_ = notifyBriefFn(artifactPath, top)
		}
	}
	return nil
}

func resolveReal(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// backfillEnabledGoogle re-runs the gated google backfill (the `mora sync google`
// route) for every ENABLED gmail/calendar source, then rebuilds the index. It is
// the single backfill seam shared by cmdSync and applySetupSelection so the setup
// menu never reimplements ingest logic (Plan 04 / D-09). Disabled sources are
// silently skipped (D-07). Returns the item count and a non-nil error if any
// source failed (freshness is the product's value — never swallow sync errors).
// backfillGoogleFn / backfillIMessageFn are the injectable sync-first seams the
// scheduled pulse-daily job (and `pulse --sync`) refresh enabled sources through
// — the SAME backfills `mora sync` runs. They default to the production functions;
// tests swap them (t.Cleanup-restore, never t.Parallel) to assert sync-first
// ordering and honest, non-aborting errors WITHOUT real network. cmdPulse calls
// these vars, not the functions directly, so the seam is the only test hook.
var (
	backfillGoogleFn   = backfillEnabledGoogle
	backfillIMessageFn = backfillEnabledIMessage
)

// notifyBriefFn is the injectable notification seam cmdPulse posts the toast
// through (D13-5 / SC#3). It defaults to notifyBriefDefault (the 13-02 production
// entry point that wires osascriptRunner + runtime.GOOS and is GOOS/env-gated +
// best-effort). Tests swap it (t.Cleanup-restore, never t.Parallel) to assert the
// notify routing WITHOUT spawning a real osascript.
var notifyBriefFn = notifyBriefDefault

// ingestSourceFn is the injectable seam cmdIngest routes per-source ingest
// through (defaults to ingestSource); tests swap it (t.Cleanup-restore, never
// t.Parallel) to assert --all's warn-and-continue ordering without real
// connectors.
var ingestSourceFn = ingestSourceDetailed

// reingestFullDays is the Gmail lookback used by `reingest --full` — ~100 years,
// effectively all-time (windowForSource computes Since = now - days; Gmail does not
// treat a negative SinceDays as all-time, so a large positive value is used).
const reingestFullDays = 36500

// connectFreshWindow is how recently a source must have cleanly synced for the
// connect path to skip its re-pull (run `mora sync google` to force).
const connectFreshWindow = time.Hour

// maxCreateAttempts bounds createMemory's re-mint loop. A collision needs two
// writers to mint the same second-granularity timestamp AND the same 4 random
// bytes (~1 in 2^32 per pair), and each retry mints fresh entropy, so exhausting
// this many attempts is astronomically improbable; the bound is a liveness
// backstop, not an expected path.
const maxCreateAttempts = 8

// newIDFn is the id-minting seam (house pattern, cf. confirmVaultRepointFn /
// ingestSourceFn). Production uses newID; tests override it to force a collision
// and exercise createMemory's re-mint retry deterministically.
var newIDFn = newID

// createMemory publishes a BRAND-NEW user memory with a collision-proof,
// create-exclusive publish. It mints an id, renders the memory, and atomicCreate()s
// it — os.Link, which fails EEXIST rather than clobbering an existing memory
// (atomicWrite's os.Rename would overwrite, silently losing the loser of a
// same-id race). On the astronomically-unlikely id collision it re-mints and
// retries, bounded by maxCreateAttempts. Returns the memory with its final
// (winning) id and Path set, ready for indexUpsert and the response.
//
// Use ONLY for new user memories (cmdWrite, MCP write_memory). Connector re-writes
// go through writeMappedMemory → atomicWrite (an existing provider memory is
// re-rendered onto its own stable path, where an idempotent overwrite is correct,
// not a collision); createMemory's anti-clobber applies specifically to freshly
// minted, non-deterministic ids.
// createMemory returns the created memory and the pending-op that marks it dirty
// (Gate 2, A5 row 1). The order is restructured for the ID retry loop: mint ID →
// compute path → markIndexDirty → atomicCreate → on EEXIST/error remove THIS
// attempt's op and re-mint, on success return the op so the caller retires it after
// the covering indexUpsert commits. Marking inside the loop is load-bearing: there
// is no path to mark until the ID exists, and a collision changes it. The returned
// op has an empty OpID when the index was not ready to be marked (cold start) — in
// which case unmarkIndexDirty is a harmless no-op.
//
// # The explicit-id option
//
// createOption is additive: every existing caller passes none and gets exactly
// the behaviour above. withExplicitMemoryID pins the id instead of minting one,
// which turns atomicCreate's create-exclusive publish into an EXACTLY-ONCE
// primitive for a caller that can derive the same id twice.
//
// The retry loop is the reason the option has to exist here rather than in a
// wrapper. A minted id treats EEXIST as a collision and re-mints; a pinned id
// must treat the very same EEXIST as "this memory is already published" and say
// so, because re-minting would be the duplicate write the caller pinned the id
// to prevent. That is one branch, and it is not expressible outside this loop.
func createMemory(ctx context.Context, cfg Config, m Memory, opts ...createOption) (Memory, pendingOp, error) {
	var options createOptions
	for _, opt := range opts {
		opt(&options)
	}
	if err := refuseOwnerConfirmedTags(m.Tags); err != nil {
		return Memory{}, pendingOp{}, err
	}
	if options.tentative {
		m.Tags = append(m.Tags, memory.TentativeTag)
		m.Trust = memory.TrustTentative
	}
	if options.ownerConfirmed {
		if options.tentative {
			return Memory{}, pendingOp{}, errors.New("a memory cannot be both tentative and owner-confirmed; nothing was written")
		}
		m.Tags = append(m.Tags, memory.OwnerConfirmedTagPrefix+memory.OwnerConfirmedDigest(m))
	}
	for attempt := 0; attempt < maxCreateAttempts; attempt++ {
		if options.explicitID != "" {
			m.ID = options.explicitID
		} else {
			m.ID = newIDFn()
		}
		body, err := renderMemory(m)
		if err != nil {
			return Memory{}, pendingOp{}, err
		}
		path, err := memoryPath(cfg, m)
		if err != nil {
			return Memory{}, pendingOp{}, err
		}
		op, merr := markIndexDirty(ctx, cfg, pendingOp{Kind: opKindWrite, Path: path, ContentSHA256: indexstore.ContentSHA256(body)})
		if merr != nil {
			// errIndexUnmarkable: abort BEFORE a single vault byte changes, so a
			// client retry cannot mint a duplicate (mcp.go's isError asymmetry).
			return Memory{}, pendingOp{}, merr
		}
		if err := atomicCreate(path, body, 0o644); err != nil {
			_ = unmarkIndexDirty(cfg, op.OpID) // this attempt's op is abandoned
			if errors.Is(err, os.ErrExist) {
				if options.explicitID != "" {
					// The caller chose this id, so EEXIST is not a collision: the
					// memory it wanted is already in the vault. Re-minting would
					// publish a second copy of the thing it pinned the id to
					// publish exactly once.
					m.Path = path
					m.VaultDir = cfg.VaultDir
					return m, pendingOp{}, errMemoryAlreadyExists
				}
				continue // id collision: re-mint and retry
			}
			return Memory{}, pendingOp{}, err
		}
		m.Path = path
		m.VaultDir = cfg.VaultDir
		return m, op, nil
	}
	return Memory{}, pendingOp{}, fmt.Errorf("create memory: could not mint a unique id after %d attempts", maxCreateAttempts)
}

// createOptions carries the optional settings of a governed create. The zero
// value is what every pre-existing caller gets.
type createOptions struct {
	explicitID     string
	tentative      bool
	ownerConfirmed bool
}

// createOption adjusts one governed create.
type createOption func(*createOptions)

// withExplicitMemoryID pins the id a governed create publishes under, instead of
// minting one.
//
// It exists for the companion capture path (graph node N21), which derives the
// id from the device, the idempotency key and the payload BEFORE it reserves the
// key, so the same capture retried after a crash resolves to the same vault
// path. The create-exclusive publish then decides the outcome: whoever gets the
// link wins, and everybody else is told the memory already exists.
func withExplicitMemoryID(id string) createOption {
	return func(o *createOptions) { o.explicitID = id }
}

// withTentative saves the memory as tentative. Only the server sets this; no
// write_memory argument reaches it.
func withTentative() createOption {
	return func(o *createOptions) { o.tentative = true }
}

// withOwnerConfirmed saves the memory owner-confirmed, with the tag bound to
// the memory as written. Only the keep action of `mora review`,
// `mora write --mine` and `mora handoff write --mine` set it; the review keep
// does so only after the proposal arguments matched the ones the owner was shown.
// (`mora confirm --mine` reaches the same owner-confirmed state through
// confirmMemory with a digest check, not through this option.)
// (The digest is not compared to the shown one: a decision with no as_of
// takes the time of the write.)
func withOwnerConfirmed() createOption {
	return func(o *createOptions) { o.ownerConfirmed = true }
}

// refuseOwnerConfirmedTags keeps every caller-supplied tag list away from the
// prefix only the owner may write.
func refuseOwnerConfirmedTags(tags []string) error {
	for _, tag := range tags {
		if strings.HasPrefix(tag, memory.OwnerConfirmedTagPrefix) {
			return fmt.Errorf("tag %q uses the reserved prefix %s; only `mora review` and --mine in the owner's terminal set it", tag, memory.OwnerConfirmedTagPrefix)
		}
	}
	return nil
}

// errMemoryAlreadyExists reports that a create with a PINNED id found the vault
// already holding it. It is not a failure: for the caller that pinned the id it
// is the successful end of an exactly-once publish, and the returned Memory
// carries the path.
var errMemoryAlreadyExists = errors.New("mora: a memory with that id is already published")

// indexSchemaVersion stamps index.db (PRAGMA user_version) with the schema this
// binary writes. Bump it whenever rebuildIndex's shape changes meaning (a new
// table or column, vector layout, salience semantics). Read paths refuse a
// mismatched index with an actionable error instead of degrading silently —
// a binary swapped across a schema change otherwise serves missing columns or
// zeroed salience (the live Phase-14 failure). 1 = the first stamped schema;
// every pre-stamp index reads as 0 and asks for one rebuild.
//
// Package var (not const) so TestUpgradePreservesState can bump it in-process
// and exercise checkIndexSchema's refusal / auto-heal path against a newer
// binary — the same seam pattern as indexAutoHeal.
//
// D's predecessor v4 (#241): memories gained provider/account columns so search.go/hybrid.go's
// retrieval arms can filter by connector source directly off the indexed row
// (an in-memory/SQL check against the SAME snapshot the arm is already
// ranking) instead of re-opening the live vault file mid-ranking — the
// indexed-snapshot-honest, truly-pre-rank design over a per-candidate
// parseMemory() disk read.
//
// E's incompatible predecessor v4 (issue #243): adds gmail_segments / gmail_segments_fts /
// gmail_segment_diagnostics, the disposable evidence-segment projection —
// an old v3 index has none of these tables, so a binary that understands
// evidence_ref must not read it as if it did.
//
// v5 is the truthful combined schema. A v3 index or either physical v4 shape
// mismatches this stamp and is rebuilt atomically from the vault; the
// incremental-upsert boundary also rejects a same-stamp partial v5.
var indexSchemaVersion = 6

// indexAutoHeal reports whether a version-stale index may be rebuilt inline at
// read time. True on the static-hash floor, where a rebuild is seconds — the
// same self-healing as rebuild-on-missing, and what saves every distributed
// user's FIRST upgrade across the stamp's introduction (their old binary's
// `upgrade` predates the post-upgrade rebuild hook, and Homebrew swaps bypass
// it entirely). False under a semantic embedder: a full re-embed takes minutes
// and must not stall an innocent MCP tool call — those users get the
// actionable error instead. Package var so tests can pin both branches.
//
// HEALTH-12 / Packet D2 door (b): this is the schema-stale auto-heal door. When the
// configured `ollama` embedder is UNREACHABLE, chooseEmbedderFor errs and this
// returns FALSE — a read against a schema-stale index then refuses with the
// actionable schema error instead of auto-healing via a silently-degraded static
// re-embed of the whole vault (the recorded incident: Ollama down flipped the old
// `!embedderIsSemantic` test ON because the substituted embedder read as static).
var indexAutoHeal = func(cfg Config) bool {
	emb, err := chooseEmbedderFor(cfg)
	if err != nil {
		return false
	}
	return !embedderIsSemantic(emb)
}

type rebuildPolicy int

const (
	policyEnforce rebuildPolicy = iota // default: block dangerous rebuilds
	policyAllow                        // --force: commit even if guard would block
	policyRefresh                      // policyEnforce, but leave rows that did not change in place
)

var errRebuildBlocked = errors.New("rebuild blocked")

// listRebuildFiles resolves the vault's memory files for an index rebuild. It is
// a package var (defaulting to allMemoryFiles) purely as a test seam: rebuild
// must LIST the vault after it holds the write lock, and a test swaps this to
// assert the immediate transaction is already open when the listing runs (see
// TestRebuildListsVaultInsideWriteLock). Only rebuildIndexWithPolicy routes
// through it; every other allMemoryFiles caller stays direct.
var listRebuildFiles = allMemoryFiles

const (
	// mcpSearchDefaultLimit is search_memory's default result count. Bumped 5→8:
	// the T2 live eval showed gold docs landing at FTS ranks #5–#7, just outside
	// the old top-5 window. Safe only because the MCP path now snippets bodies
	// (snippetMemories) — 8 full bodies would blow the MCP token budget.
	mcpSearchDefaultLimit = 8
	// mcpListEntitiesDefaultLimit is list_entities' default row count. Trimmed
	// 200→150 by Packet C's MCP envelope break (C4): list_entities used to
	// return a BARE array, which toCallToolResult never mirrors into
	// structuredContent (only object-shaped values are — mcp.go's text[0]=='{'
	// check); wrapped as {entities, health} it now IS object-shaped, so the
	// full array is counted TWICE in the T0 budget gate. 150 keeps the wrapped,
	// doubled envelope under the unchanged 8000-token list_entities ceiling on
	// the T0 fixture (mora_mcp_budget_test.go) with headroom — the ceiling
	// itself is NOT raised (Packet C acceptance).
	mcpListEntitiesDefaultLimit = 150
	// searchSnippetLen caps each search_memory result body for the token-budgeted
	// MCP surface (full bodies blew the T0 ceiling). Agents fetch full text via
	// read_memory by id. Matches think's thinkSnippetLen.
	searchSnippetLen = 240
	// searchMemoryResultsBudgetBytes caps the AGGREGATE byte size of the
	// search_memory results array. snippetMemories already bounds each row
	// (searchSnippetLen), but nothing bounded the TOTAL — a large `limit` arg
	// could still blow the MCP window. Derived to hold search_memory's 8000-token
	// envelope ceiling (mora_mcp_budget_test.go): toCallToolResult ships the
	// payload ~2.4× (indented text block + structuredContent mirror), so the
	// pre-envelope results must stay near a third of the ceiling —
	// 8000·charsPerToken/2.4 ≈ 13K, floored to 11K for headroom over the freshness
	// map + JSON frame. budgetSearchResults cuts on whole-Memory boundaries.
	searchMemoryResultsBudgetBytes = 11000
)

// mcpMaxRequestBytes caps one JSON-RPC request line. bufio.Scanner's 64KB
// default is too small for real tool calls (a write_memory body or a think
// query with pasted context), and overflowing it doesn't drop the request —
// it kills the whole server mid-session. 4MB is far above any legitimate
// call yet still bounds a runaway client.
const mcpMaxRequestBytes = 4 << 20

// mcpInstructions is server-level usage guidance returned in the MCP initialize
// response. Clients (Claude Code, Codex) inject it into the model's context, so
// it is how a fresh agent learns Mora exists and when to reach for it — without
// it the tools sit unused and the agent keeps starting cold. Keep it tight and
// imperative.
const mcpInstructions = mcppkg.OpenInstructions

// MCP context_memory budget. Agents speak tokens (Neil's pilot asked for a
// ~20k-token per-call ceiling — the 2k-char default was too sparse to be useful
// directly), so the public knob is max_tokens. The engine stays char-based:
// buildContext truncates in runes and a pure-Go tokenizer would be a dependency
// we don't need for a guardrail, so we approximate ~charsPerToken chars/token.
const (
	charsPerToken         = mcppkg.CharsPerToken
	defaultContextTokens  = mcppkg.DefaultContextTokens
	maxContextTokens      = mcppkg.MaxContextTokens
	largeContextMaxTokens = mcppkg.LargeContextMaxTokens
)

// mcpDigestEnvelopeDivisor budgets the COMPACT digest payload so the full
// CallToolResult ENVELOPE stays under the requested token ceiling. The envelope
// carries the payload twice (an INDENTED text block + the structuredContent
// mirror — the generic toCallToolResult shape shared by every object tool, a
// separate concern from D-05's digest-internal doubling) and MarshalIndent
// inflates nested arrays, so the envelope runs ~3× the compact payload. We budget
// the compact sections to budgetChars/divisor so digest_max lands under 20000 and
// digest_default under its 6000-token budget with headroom. It is a guardrail
// constant, not exact accounting (the codebase's whole budget unit is approximate).
const mcpDigestEnvelopeDivisor = mcppkg.EnvelopeDivisor

// mcpDigestMaxItems is the GENEROUS per-source cap the MCP digest surfaces so the
// byte budget (not the human-brief cap of digestDefaultCap=8) governs how many
// items ship — that is what lets max_tokens actually scale the payload (D-05
// knob-alive). It bounds the work (no truly-unbounded section) while being large
// enough that the 20k budget can hold strictly more than the 6k default. The MCP
// path is always preview, so this never affects the watermark.
const mcpDigestMaxItems = 500

// scheduleCommands maps each scheduled job to its `mora <args>` command line.
//
// pulse-daily enters through `schedule run pulse-daily`, whose durable wrapper
// opens the daily-brief loop gate and passes its run identity to the advancing
// pulse. The 08:00 calendar interval (launchdSchedule) plus the dropped RunAtLoad
// (see schedulePlistFor) make it a once-daily commit — and the loop gate makes a
// duplicate scheduler fire a durable no-op rather than a second advance.
//
// Phase 13 (D13-5) makes pulse-daily the sole caller that opts into the
// sync-first + persist + notify trio: --sync refreshes enabled sources before the
// build (honest, non-aborting), --brief-file persists the dated vault artifact,
// and --notify posts the gated macOS toast. --write/--digest/--advance are
// preserved verbatim; --advance remains the ONLY watermark-commit surface (D-02).
var scheduleCommands = map[string]string{
	"pulse-daily":   "schedule run pulse-daily",
	"index-hourly":  "index rebuild",
	"backup-daily":  "backup",
	"lint-weekly":   "lint",
	"ingest-hourly": "ingest run --all",
	"git-daily":     "sync git",
	"update-daily":  "upgrade --scheduled-check",
	// doctor-pulse (HEALTH-02 delivery): the freshness-only alarm, run daily
	// AFTER the 08:00 brief so a source that went dark overnight is caught
	// within the day rather than waiting for the next time someone reads a brief.
	"doctor-pulse": "doctor --pulse",
}

type scheduleCommandRunner func(name string, args ...string) ([]byte, error)

var runScheduleCommand scheduleCommandRunner = func(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// linkPublish is the create-exclusive publish primitive (defaults to os.Link).
// Seam: tests override it to simulate a filesystem that refuses hard links and so
// exercise atomicCreate's fallback path on an ordinary filesystem.
var linkPublish = os.Link

// atomicCreate publishes body at path with a CREATE-EXCLUSIVE guarantee: unlike
// atomicWrite (whose final os.Rename REPLACES any existing target, last-writer-
// wins), atomicCreate never clobbers an existing file — a second writer racing
// onto the SAME path fails with os.ErrExist so exactly one wins and the caller
// (createMemory) re-mints a fresh id.
//
// PRIMARY path: os.Link the staged temp onto path. Link is BOTH create-exclusive
// (fails EEXIST, never replaces) AND content-atomic (the published name appears
// fully formed), so there is no torn-read window. This mirrors loop.go's proven
// publishLockFile; on Windows os.Link maps to CreateHardLinkW, which likewise
// fails ERROR_ALREADY_EXISTS on a present target.
//
// FALLBACK path: some filesystems (exFAT/FAT32 USB sticks, some SMB/NFS mounts)
// do not support hard links, so os.Link returns EPERM/ENOTSUP/EOPNOTSUPP (POSIX)
// or ERROR_NOT_SUPPORTED (Windows) — never os.ErrExist. vault_dir is
// user-configurable, so a hard failure here would regress `mora write` / MCP
// write_memory below where the old atomicWrite (plain os.Rename) worked. On that
// (and only that) error class we preserve the no-clobber guarantee without a
// hard link. Windows moves the complete staged file with MoveFileEx without
// REPLACE_EXISTING or COPY_ALLOWED: an existing destination makes it fail,
// and no intermediate body is published. Unix claims path with O_CREATE|O_EXCL
// then atomically renames the staged file over its own empty placeholder.
// POSIX rename never removes the destination between claim and publication.
// The staged file's explicit mode survives publication on both paths.
//
// On the Unix fallback only, readers can observe an empty placeholder (also
// possible after a crash). parseMemory rejects that as missing frontmatter;
// readers that skip parse errors omit it until publication completes. Neither
// fallback writes body bytes into the published path, so readers cannot accept
// valid frontmatter with a partially written body.
//
// A link error that is NEITHER os.ErrExist NOR the link-unsupported class is a
// real fault and surfaces as-is — never masked as a collision or silently routed
// through the slower fallback.
func atomicCreate(path string, body []byte, mode os.FileMode) error {
	return atomicio.CreateExclusive(path, body, mode, atomicio.ClaimOptions{Link: linkPublish, Unsupported: linkUnsupported})
}

// usagePhaseTimings is the compact, content-free phase breakdown for one MCP
// tools/call. Retrieval/assembly are pointers because they are emitted only for
// handlers (currently read_memory) whose phases are already cleanly separable.
// randRead is the entropy seam (defaults to crypto/rand.Read). Tests override it
// to simulate an unavailable OS CSPRNG and exercise newID's fallback branch.
var randRead = rand.Read

// warnRandFallback surfaces (once per mint) that newID fell back off crypto/rand.
// Seam: tests replace it to observe that the fallback is not silent, without
// capturing the real os.Stderr.
var warnRandFallback = func() {
	fmt.Fprintln(os.Stderr, "warn: crypto/rand unavailable; deriving memory id suffix from math/rand (still unique, but not cryptographically random)")
}

// ftsStopwords are content-free English function words. They carry near-zero
// discriminative signal but, when OR-joined into the FTS MATCH, balloon the
// candidate pool and let documents that match several common words (while
// missing the rare, meaningful terms) rank competitively — "OR-dilution".
// Deliberately conservative: only true function words, NO question-content or
// borderline-topical words (actually/most/now/latest/plan/…) which can be
// discriminative in a real query.
var ftsStopwords = map[string]bool{
	"a": true, "about": true, "am": true, "an": true, "and": true, "are": true,
	"as": true, "at": true, "be": true, "been": true, "being": true, "but": true,
	"by": true, "can": true, "could": true, "did": true, "do": true, "does": true,
	"doing": true, "for": true, "from": true, "had": true, "has": true, "have": true,
	"how": true, "i": true, "if": true, "in": true, "into": true, "is": true,
	"it": true, "its": true, "me": true, "my": true, "of": true, "on": true,
	"or": true, "our": true, "so": true, "that": true, "the": true, "their": true,
	"them": true, "then": true, "there": true, "these": true, "they": true,
	"this": true, "to": true, "was": true, "we": true, "were": true, "what": true,
	"when": true, "which": true, "who": true, "will": true, "with": true,
	"would": true, "you": true, "your": true,
}

// docxMaxDecompressed caps the decompressed bytes read from word/document.xml. A
// .docx is a ZIP, so a few-KB file can decompress to gigabytes (a zip bomb); the
// LimitReader stops well before that. Past the cap the XML is truncated and the
// decoder errors — extractDocxText returns that error and the file is skipped.
const docxMaxDecompressed = 8 << 20 // 8 MiB
