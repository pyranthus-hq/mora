package mora

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	doctorpkg "github.com/pyranthus-hq/mora/internal/doctor"
	"github.com/pyranthus-hq/mora/internal/google"
	healthpkg "github.com/pyranthus-hq/mora/internal/health"
	"github.com/pyranthus-hq/mora/internal/imessage"
	"github.com/pyranthus-hq/mora/internal/operation"
	"github.com/pyranthus-hq/mora/internal/whatsapp"
)

// doctorCheck is one named health probe. Critical checks gate `--strict` (and
// the JSON report's `healthy`); non-critical ones are advisory only — notably
// the iMessage/macOS surfaces, which "warn" off-darwin without meaning Mora is
// broken, so a Linux regression run still reports healthy.
type doctorCheck = doctorpkg.Check

// doctorReport is the machine-readable shape emitted by `mora doctor --json`,
// designed so a release regression harness can gate on `.healthy` (and inspect
// individual checks) instead of scraping human text.
type doctorReport struct {
	Healthy           bool          `json:"healthy"`
	Checks            []doctorCheck `json:"checks"`
	StorageBytes      int64         `json:"storage_bytes"`
	StorageStatus     string        `json:"storage_status"`
	GitSyncConfigured bool          `json:"git_sync_configured"`
	// Share egress surface (`mora share`): how many scopes this machine
	// publishes and how many foreign corpora it subscribes to.
	SharePublishes     int           `json:"share_publishes"`
	ShareSubscriptions int           `json:"share_subscriptions"`
	Version            string        `json:"version"`
	Platform           string        `json:"platform"`
	RebuildBlock       *rebuildBlock `json:"rebuild_block,omitempty"`
	// Sources is the per-connector freshness snapshot (HEALTH-01/-03). Always a
	// deterministic non-null array — `[]` on a vault with no enabled sources,
	// never `null` — so a JSON consumer never needs a nil-check.
	Sources []sourceHealth `json:"sources"`
	// Index and Producers are the Gate 2 typed arms (HEALTH-09/-10/-11/-12). Index
	// is a value (always present); Producers is a deterministic non-null array —
	// `[]` when nothing is expected (a user who scheduled nothing is never nagged),
	// one record per expected producer in the normal case, or one typed ledger
	// failure matching producer_ledger_readable when the ledger cannot be read.
	Index         indexHealth          `json:"index"`
	Producers     []producerHealth     `json:"producers"`
	Activities    []operationActivity  `json:"activities"`
	StampCoverage []stampCoverage      `json:"stamp_coverage"`
	Observed      []doctorObservation  `json:"observed"`
	Diagnosis     []doctorDiagnosis    `json:"diagnosis"`
	Repairable    bool                 `json:"repairable"`
	RepairPlan    []doctorRepairAction `json:"repair_plan"`
	Verification  []doctorVerification `json:"verification"`
	// AgentRelaxations lists active agent profiles that loosen the remote
	// defaults (raw sources on, write open, deletion allowed). Always a
	// non-null array — `[]` when no profile relaxes. Non-critical checks
	// `agent_remote_defaults:<name>` accompany each entry. Overlap note:
	// #548/#554 also edit doctor.go (auth history / orphaned receipts);
	// this field and its checks are additive on the agent-profiles branch.
	AgentRelaxations []agentRemoteRelaxation `json:"agent_relaxations"`
	// PendingMCPProposals counts propose-mode writes still waiting for
	// `mora mcp proposals approve` (for example, left over from v0.15.3, whose
	// default staged every agent write). Additive; omitted when zero.
	PendingMCPProposals int `json:"pending_mcp_proposals,omitempty"`
	// TentativeMemories counts agent notes saved but not yet confirmed by the
	// owner (tag mora-tentative). Additive; omitted when zero.
	TentativeMemories int `json:"tentative_memories,omitempty"`
	// LastGiven is the newest line of the given log. Omitted when the log is empty.
	LastGiven *doctorLastGiven `json:"last_given,omitempty"`
}

type doctorLastGiven struct {
	At      string `json:"at"`
	Surface string `json:"surface"`
	Count   *int   `json:"count,omitempty"`
}

type doctorObservation struct {
	Subject              string `json:"subject"`
	Status               string `json:"status"`
	ObservedAt           string `json:"observed_at"`
	EvidenceCode         string `json:"evidence_code,omitempty"`
	DiagnosticEvidenceID string `json:"diagnostic_evidence_id,omitempty"`
}

type doctorDiagnosis struct {
	Subject   string `json:"subject"`
	Code      string `json:"code"`
	ErrorCode string `json:"error_code,omitempty"`
}

type doctorRepairAction struct {
	ID               string `json:"id"`
	Mutation         string `json:"mutation"`
	Target           string `json:"target"`
	Safe             bool   `json:"safe"`
	ApprovalRequired bool   `json:"approval_required"`
}

type doctorVerification struct {
	ActionID         string                      `json:"action_id"`
	Before           string                      `json:"before"`
	After            string                      `json:"after"`
	Verified         bool                        `json:"verified"`
	Retirements      []operation.Retirement      `json:"retirements,omitempty"`
	Acknowledgements []operation.Acknowledgement `json:"acknowledgements,omitempty"`
	Detail           string                      `json:"detail,omitempty"`
}

func buildDoctorDiagnostics(checks []doctorCheck, sources []sourceHealth, now time.Time) ([]doctorObservation, []doctorDiagnosis) {
	observed := make([]doctorObservation, 0, len(checks)+len(sources))
	diagnoses := make([]doctorDiagnosis, 0)
	at := now.UTC().Format(time.RFC3339)
	for _, check := range checks {
		status := "passed"
		if !check.OK {
			status = "failed"
			diagnoses = append(diagnoses, doctorDiagnosis{Subject: check.Name, Code: "check_failed"})
		}
		observed = append(observed, doctorObservation{Subject: check.Name, Status: status, ObservedAt: at})
	}
	for _, source := range sources {
		observed = append(observed, doctorObservation{Subject: "source:" + source.Key, Status: source.State, ObservedAt: at, EvidenceCode: source.ErrorCode, DiagnosticEvidenceID: source.DiagnosticEvidenceID})
		code := ""
		switch source.State {
		case healthNever:
			if source.ErrorCode != "" || source.LastError != "" {
				code = "cause_unverified"
			} else {
				code = "source_unobserved"
			}
		case healthStale:
			code = "source_stale"
		case healthFailed:
			if source.ErrorCode == errCodeConnectorUnauthorized {
				code = "authorization_failed"
			} else {
				code = "cause_unverified"
			}
		}
		if code != "" {
			diagnoses = append(diagnoses, doctorDiagnosis{Subject: "source:" + source.Key, Code: code, ErrorCode: source.ErrorCode})
		}
	}
	return observed, diagnoses
}

func doctorCheckFailed(checks []doctorCheck, name string) bool {
	for _, check := range checks {
		if check.Name == name {
			return !check.OK
		}
	}
	return false
}

func planDoctorRepairs(checks []doctorCheck, cfg Config, tokenDir string, now time.Time) []doctorRepairAction {
	actions := make([]doctorRepairAction, 0, 4)
	if doctorCheckFailed(checks, "tokens_disjoint_from_vault") {
		actions = append(actions, doctorRepairAction{
			ID: "relocate_token_dir", Mutation: "relocate_outside_vault", Target: tokenDir,
			Safe: false, ApprovalRequired: true,
		})
	}
	if doctorCheckFailed(checks, "token_dir") && disjointRealPaths(cfg.VaultDir, tokenDir) {
		if _, err := os.Stat(tokenDir); errors.Is(err, os.ErrNotExist) {
			actions = append(actions, doctorRepairAction{
				ID: "create_token_dir", Mutation: "mkdir", Target: tokenDir,
				Safe: true, ApprovalRequired: true,
			})
		}
	}
	// Orphaned ingest receipts: expired heartbeat + confirmed-dead owner. Rebuild-only
	// does not prune them (#478 is same-kind Begin). Plan names exact run ids; apply
	// never invents completion and retains uncovered journal evidence as failed.
	uncovered, coverageErr := uncoveredIngestRunIDs(cfg)
	if abandoned, err := listAbandonedDeadOwners(cfg, operationKindIngest, now, operationProcessAlive); err == nil && coverageErr == nil && len(abandoned) > 0 {
		runs := make([]string, 0, len(abandoned))
		for _, r := range abandoned {
			disposition := operation.RetirementRemoved
			if uncovered[r.RunID] {
				disposition = operation.RetirementFailedUncovered
			}
			runs = append(runs, r.RunID+"="+disposition)
		}
		actions = append(actions, doctorRepairAction{
			ID: "retire_abandoned_ingest", Mutation: "retire_dead_owner_receipts",
			Target: strings.Join(runs, ","),
			Safe:   true, ApprovalRequired: true,
		})
	}
	// The terminal owner_abandoned receipts that action retains are red forever:
	// no writer, rebuild, or age-based prune can ever clear one (#498). An explicit
	// named acknowledgement is the operator's only exit. It is planned separately
	// from the retirement above, and off this run's pre-retirement state, so a
	// receipt is never acknowledged in the same breath that created it.
	if reviewed, err := listUnacknowledgedAbandoned(cfg, operationKindIngest, now); err == nil && len(reviewed) > 0 {
		runs := make([]string, 0, len(reviewed))
		for _, r := range reviewed {
			runs = append(runs, r.RunID)
		}
		actions = append(actions, doctorRepairAction{
			ID: "acknowledge_abandoned_ingest", Mutation: "acknowledge_abandoned_receipts",
			Target: strings.Join(runs, ","),
			Safe:   true, ApprovalRequired: true,
		})
	}
	// Retire before rebuild can compact journals or complete their header runs.
	if doctorCheckFailed(checks, "index_db") || doctorCheckFailed(checks, "index_fresh") || doctorCheckFailed(checks, "index_matches_vault") {
		actions = append(actions, doctorRepairAction{
			ID: "rebuild_index", Mutation: "rebuild_derived_index", Target: dbPath(cfg),
			Safe: true, ApprovalRequired: true,
		})
	}
	return actions
}

func hasSafeDoctorRepair(actions []doctorRepairAction) bool {
	for _, action := range actions {
		if action.Safe {
			return true
		}
	}
	return false
}

func applyDoctorRepairs(ctx context.Context, cfg Config, actions []doctorRepairAction) ([]doctorVerification, error) {
	verification := make([]doctorVerification, 0, len(actions))
	var repairErrors []error
	for _, action := range actions {
		if !action.Safe {
			continue
		}
		result := doctorVerification{ActionID: action.ID, Before: "failed", After: "failed"}
		var err error
		switch action.ID {
		case "create_token_dir":
			err = os.MkdirAll(action.Target, 0o700)
			if err == nil {
				_, err = os.Stat(action.Target)
			}
		case "rebuild_index":
			_, err = rebuildIndex(ctx, cfg)
			if err == nil {
				err = verifyDoctorIndexRepair(cfg)
			}
		case "retire_abandoned_ingest":
			planned := map[string]string{}
			for _, target := range strings.Split(action.Target, ",") {
				id, disposition, ok := strings.Cut(target, "=")
				if !ok || !validOperationToken(id) || (disposition != operation.RetirementRemoved && disposition != operation.RetirementFailedUncovered) {
					err = fmt.Errorf("invalid retirement target %q; re-plan repair", target)
					break
				}
				planned[id] = disposition
			}
			if err != nil {
				break
			}
			var uncovered map[string]bool
			uncovered, err = uncoveredIngestRunIDs(cfg)
			if err == nil {
				result.Retirements, err = retireAbandonedDeadOwners(cfg, operationKindIngest, doctorClock(), operationProcessAlive, uncovered, planned)
				if err == nil {
					actual := map[string]string{}
					for _, retired := range result.Retirements {
						actual[retired.RunID] = retired.Action
					}
					var skipped []string
					for id, disposition := range planned {
						if actual[id] != disposition {
							skipped = append(skipped, id)
						}
					}
					sort.Strings(skipped)
					if len(skipped) > 0 {
						err = fmt.Errorf("skipped %s: receipt no longer eligible or publication evidence changed; re-plan repair", strings.Join(skipped, ","))
					}
				}
			}
		case "acknowledge_abandoned_ingest":
			var planned []string
			for _, target := range strings.Split(action.Target, ",") {
				if !validOperationToken(target) {
					err = fmt.Errorf("invalid acknowledgement target %q; re-plan repair", target)
					break
				}
				planned = append(planned, target)
			}
			if err != nil {
				break
			}
			result.Acknowledgements, err = acknowledgeAbandoned(cfg, operationKindIngest, doctorClock(), planned)
			if err == nil {
				// Verify against the after state, not the returned rows: every planned
				// receipt must have left the unacknowledged set. A receipt that changed
				// shape under us (or could not be stamped) is reported, never glossed.
				var remaining []operation.AbandonedReceipt
				remaining, err = listUnacknowledgedAbandoned(cfg, operationKindIngest, doctorClock())
				if err == nil {
					stillRed := map[string]bool{}
					for _, r := range remaining {
						stillRed[r.RunID] = true
					}
					var skipped []string
					for _, id := range planned {
						if stillRed[id] {
							skipped = append(skipped, id)
						}
					}
					sort.Strings(skipped)
					if len(skipped) > 0 {
						err = fmt.Errorf("skipped %s: receipt is no longer a reviewable abandoned ingest receipt; re-plan repair", strings.Join(skipped, ","))
					}
				}
			}
		default:
			err = fmt.Errorf("unknown doctor repair action %q", action.ID)
		}
		if err == nil {
			result.After = "passed"
			result.Verified = true
		}
		if err != nil {
			result.Detail = err.Error()
		}
		verification = append(verification, result)
		if err != nil {
			repairErrors = append(repairErrors, fmt.Errorf("doctor repair %s: %w", action.ID, err))
		}
	}
	return verification, errors.Join(repairErrors...)
}

// verifyDoctorIndexRepair re-evaluates the predicates that can plan a rebuild.
// A committed database alone does not prove that pending journals were covered.
func verifyDoctorIndexRepair(cfg Config) error {
	var failed []string
	if _, err := os.Stat(dbPath(cfg)); err != nil {
		failed = append(failed, "index_db: "+err.Error())
	}
	idx := indexHealthOf(cfg, doctorClock())
	if idx.State != idxFresh && idx.State != idxRefreshing {
		detail := fmt.Sprintf("index_fresh: state=%s, pending_ops=%d", idx.State, idx.PendingOps)
		if idx.LastError != "" {
			detail += ": " + idx.LastError
		}
		failed = append(failed, detail)
	}
	if ok, _ := indexMatchesVault(cfg); !ok {
		failed = append(failed, "index_matches_vault: committed manifest does not match the vault")
	}
	if len(failed) == 0 {
		return nil
	}
	return fmt.Errorf("rebuild completed but verification failed (%s); doctor will re-plan while index checks fail; inspect pending operations and ingest journals for active runs or paths the vault rebuild cannot cover before retrying", strings.Join(failed, "; "))
}

// doctorClock is the wall clock doctor's freshness checks (and --pulse) resolve
// against — a var (mirrors briefClock/prepClock) so tests can pin "now" instead
// of racing the real clock (D-03 determinism invariant: no time.Now() in a
// check path). Production never reassigns it.
var doctorClock = time.Now

// doctorNotifyRunner is the injectable exec seam `doctor --pulse` posts its
// toast through (notify.go's notifyRunner). Defaults to the real osascript
// runner; tests swap it (t.Cleanup-restore, never t.Parallel) to capture argv
// without spawning a process, mirroring notify_test.go's recordingRunner.
var doctorNotifyRunner notifyRunner = osascriptRunner

// operationActivityHealthy decides whether one activity keeps
// operation_healthy:<kind>:<run> green. An acknowledged owner_abandoned receipt
// is the single exception: the state is still a truthful terminal failure and
// the receipt stays visible, but the operator has reviewed it, so it no longer
// holds the check red forever (#498). Nothing else can be acknowledged.
func operationActivityHealthy(a operationActivity) bool {
	if a.State == operationStalled {
		return false
	}
	return a.State != operationFailed || a.Acknowledged()
}

// abandonedIngestRecoveryLines is the operator recovery guidance for a retained
// terminal failed / owner_abandoned ingest receipt (#498). Every other
// permanently-red doctor condition names its remedy and the exact command; this
// one used to print a bare field dump with no resolving action at all.
//
// The recovery is deliberately specific about what the data state actually is.
// RecordPublishedPath journals a vault path only AFTER the file is published, so
// files this run already wrote are durable in the vault — it is the derived index
// that has not covered them, and `mora index rebuild` is what covers a journaled
// path (recovery.CompactJournal runs from the rebuild). Whatever the dead run had
// not fetched yet is a different gap, and only re-running that source's sync can
// close it. Receipts carry no source identity, so the source is named as a
// placeholder; `mora sync` takes a source TYPE from a fixed vocabulary, not an
// instance name, so the guidance points at its usage rather than inventing a name.
//
// The published count is Counts.Materialized, never Counts.Files: Files is an
// index_rebuild field (len(files) in the vault) and no ingest writer sets it, so
// printing it reported 0 published items on every real receipt — the exact
// opposite of why the receipt was retained. Materialized is what ingest records as
// published (Items mirrors it), and it is still 0 when the owner died before the
// awaiting_rebuild heartbeat reported counts. Retention itself proves work landed
// (UncoveredRunIDs needs an uncovered journal PATH line, not just a header), so the
// zero-count case says the count is unknown rather than claiming nothing landed.
//
// `mora doctor --repair` requires `--json`, so the printed commands include it.
func abandonedIngestRecoveryLines(a operationActivity) []string {
	if a.Acknowledged() {
		return []string{fmt.Sprintf("acknowledged %s by an operator — retained as evidence and now subject to ordinary terminal retention", a.AcknowledgedAt)}
	}
	lines := []string{
		"the ingest owner process died mid-run (heartbeat expired, owner gone); no writer, rebuild, or",
		"prune will ever clear this receipt, so it is intentionally red until you act on it",
	}
	if n := a.Counts.Materialized; n > 0 {
		lines = append(lines,
			fmt.Sprintf("data impact: the %d item(s) this run had already published are in the vault but no", n),
			"rebuild has indexed them, and anything it had not fetched yet never arrived")
	} else {
		lines = append(lines,
			"data impact: this run died before it reported counts; whatever it had already published is in",
			"the vault but no rebuild has indexed it, and anything it had not fetched yet never arrived")
	}
	return append(lines,
		"this run's work is incomplete — recover: `mora index rebuild` to index what landed, then",
		"`mora sync <source-type>` (run `mora sync` for the list) to refetch the rest; once reviewed,",
		"`mora doctor --repair --dry-run --json` to preview and `mora doctor --repair --yes --json` to acknowledge",
	)
}

// sourceHealthDetailLine renders one unhealthy source's human-readable line,
// e.g. "gmail        FAILED — last success 52h ago — database or disk is full (13)".
func disjointRealPaths(vault, tokenDir string) bool { return doctorpkg.PathsDisjoint(vault, tokenDir) }
func looksSynced(path string) bool                  { return doctorpkg.LooksSynced(path) }
func doctorFailSummary(checks []doctorCheck) string { return doctorpkg.FailSummary(checks) }
func humanizeAgo(d time.Duration) string            { return doctorpkg.HumanizeAgo(d) }
func printIMessageReadiness(cfg Config, stdout io.Writer, setupVariant bool) bool {
	return doctorpkg.PrintIMessageReadiness(stdout, setupVariant, doctorpkg.IMessageSeams{GOOS: runtimeGOOS, ChatDBPath: func() string { return chatDBPath(cfg) }, Stat: os.Stat, ProbeReadable: imessage.ProbeReadable})
}

// printWhatsAppReadiness probes and prints the WhatsApp readiness checks
// (macOS gate, ChatStorage.sqlite presence, real read probe for Full Disk
// Access). Presentation lives in internal/doctor; mora injects the facts — the
// same seam split as printIMessageReadiness. Returns true only when all pass.
func printWhatsAppReadiness(cfg Config, stdout io.Writer) bool {
	return doctorpkg.PrintWhatsAppReadiness(stdout, doctorpkg.WhatsAppSeams{GOOS: runtimeGOOS, DBPath: func() string { return whatsAppDBPath(cfg) }, Stat: os.Stat, ProbeReadable: whatsapp.ProbeReadable})
}

// whatsAppDBPath is the default local WhatsApp Desktop database location,
// derived from the context-resolved home so injected sandboxes never probe the
// real store.
func whatsAppDBPath(cfg Config) string {
	return whatsapp.DefaultDBPath(cfg.HomeDir())
}

func sourceHealthDetailLine(h sourceHealth, now time.Time) string {
	var status string
	switch h.State {
	case healthNever:
		return fmt.Sprintf("%-12s NEVER SYNCED", h.Key)
	case healthFailed:
		status = "FAILED"
	case healthStale:
		status = "STALE"
	default:
		status = strings.ToUpper(h.State)
	}
	ago := "unknown"
	if t, err := time.Parse(time.RFC3339, h.LastSuccessAt); err == nil {
		ago = humanizeAgo(now.Sub(t))
	}
	line := fmt.Sprintf("%-12s %s — last success %s ago", h.Key, status, ago)
	if h.LastError != "" {
		line += " — " + h.LastError
	}
	return line
}

// chatCoverageLine says how many of the active chats a source copies.
func chatCoverageLine(h sourceHealth) string {
	line := fmt.Sprintf("%-12s copies %s with a message in the last %d days", h.Key, h.Chats, h.Chats.Days)
	if h.Chats.MostLeftOut() {
		line += "; more than half are not copied"
		if h.Chats.Chosen {
			line += ", because of your choice of chats. To copy all: mora connect imessage --all-chats"
		}
	}
	return line
}

// cmdDoctorPulse is `mora doctor --pulse` (HEALTH-02 delivery): the freshness-
// only health check meant to run on a schedule. It skips every other doctor
// check, posts a best-effort native toast when unhealthy (notifyHealthAlarm —
// GOOS/env-gated, best-effort, never fails the check itself), and returns a
// TYPED exit-code error so main() exits 2 — a plain error maps to exit 1 and
// could never distinguish "sick" from "broken" for a caller/automation.
// --pulse --json emits ONLY the sources array (no banner text, no other
// checks); --pulse --strict is a no-op (--pulse already exits 2 on its own).
func cmdDoctorPulse(cfg Config, now time.Time, jsonOut bool, stdout, stderr io.Writer) error {
	// Phase 1 (evaluate): classify the PRIOR ledger — INCLUDING the watchman's own
	// prior doctor-pulse stamp — before writing anything, so a genuinely-missed
	// cadence is honestly reported (E4). --pulse now covers sources, the index arm
	// AND producer liveness; still freshness-only in spirit (no O(vault) walk).
	srcHealth := sourceHealthAll(cfg, now)
	banner := healthBannerFrom(Health{
		Sources:    srcHealth,
		Index:      indexHealthOf(cfg, now),
		Producers:  producerHealthAll(cfg, now),
		Activities: operationActivities(cfg, now, operationProcessAlive),
	})

	// Phase 2 (stamp): AFTER evaluation, record that THIS pulse ran to COMPLETION —
	// unconditionally on the completion path, including the exit-2 path (E4). A dead
	// watchman must be an alarm, not silence: "doctor-pulse succeeded" means the pulse
	// executed, NOT that everything is healthy, so a legitimately-failing source can
	// never rot the watchman arm to stale. Best-effort (never turns exit-2 into exit-1
	// or masks the verdict). Only the scheduled --pulse path stamps — a plain
	// `mora doctor` never advances it, so a dev running doctor once cannot silence the
	// watchman for a cadence. nonInteractive from the writer gates ADOPTION only.
	defer func() { _ = withProducerStamp(cfg, "doctor-pulse", now, !writerIsTTY(stdout), nil) }()

	if jsonOut {
		if err := emitReceipt(stdout, "mora.doctor.pulse", 1, struct {
			Sources []sourceHealth `json:"sources"`
		}{Sources: srcHealth}); err != nil {
			return err
		}
	}

	if banner == "" {
		if !jsonOut {
			sty := newStyler(stdout, false)
			fmt.Fprintf(stdout, "%s all sources fresh\n", sty.ok("ok  "))
		}
		return nil
	}

	if !jsonOut {
		fmt.Fprintln(stdout, banner)
	}
	_ = notifyHealthAlarm(banner, doctorNotifyRunner, runtimeGOOS())
	// Blank message: the banner/JSON already printed above (mirrors loop.go's
	// exitCodeError convention — a non-empty message would double-print to stderr).
	return exitCodeError{code: 2}
}

// doctorFailSummary lists the failing critical checks for the --strict error.

func cmdDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) >= 1 && args[0] == "check" {
		return cmdDoctorCheck(ctx, args[1:], stdout)
	}
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "emit a machine-readable JSON health report (with --pulse: only the sources array)")
	strict := fs.Bool("strict", false, "exit non-zero if a critical health check fails (a no-op alongside --pulse, which already exits 2 on any unhealthy source)")
	pulse := fs.Bool("pulse", false, "run ONLY the per-source freshness checks; post a native toast and exit 2 when any source is unhealthy, exit 0 when all are fresh")
	repair := fs.Bool("repair", false, "plan or apply safe Doctor repairs")
	dryRun := fs.Bool("dry-run", false, "preview exact repair mutations without applying them")
	yes := fs.Bool("yes", false, "approve safe repair mutations")
	forgetProducer := fs.String("forget-producer", "", "retire a producer by name: remove its expectation and evidence so a stopped or wrongly-adopted job stops reddening health")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if (*dryRun || *yes) && !*repair {
		return fmt.Errorf("--dry-run/--yes require --repair")
	}
	if *repair && !*jsonOut {
		return fmt.Errorf("doctor --repair requires --json")
	}
	if *repair && !*dryRun && !*yes {
		return fmt.Errorf("refusing to repair without --yes (use --dry-run --json to preview)")
	}

	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	now := doctorClock()

	if *forgetProducer != "" {
		if err := forgetProducerLedger(cfg, *forgetProducer); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "retired producer %q (expectation + evidence removed)\n", *forgetProducer)
		return nil
	}

	if *pulse {
		return cmdDoctorPulse(cfg, now, *jsonOut, stdout, stderr)
	}

	tokenDir := filepath.Join(cfg.ConfigDir, "tokens")
	_, vErr := os.Stat(cfg.VaultDir)
	_, iErr := os.Stat(dbPath(cfg))
	_, tErr := os.Stat(tokenDir)
	sources, _ := loadSources(cfg)

	// Ordered so both the JSON report and the text output are deterministic.
	// Critical = "Mora is actually broken if false": the vault is gone, the
	// index is missing, or tokens are colocated with the vault (a data-egress
	// hazard). token_dir/sources_config are advisory (a freshly seeded vault has
	// neither tokens nor configured connectors yet, and that is fine).
	shares, sharesErr := loadShares(cfg)

	checks := []doctorCheck{
		{Name: "vault", OK: vErr == nil, Critical: true},
		{Name: "index_db", OK: iErr == nil, Critical: true},
		{Name: "token_dir", OK: tErr == nil && !strings.HasPrefix(tokenDir, cfg.VaultDir), Critical: false},
		// ▸R sources_config needs a PREDICATE, not just a count: loadSources returns
		// DISABLED rows too, so `len(sources) > 0` stayed green after `mora sources
		// disable gmail` while deleting every source_fresh:* check. Critical now, and
		// green only if some source is enabled OR there is no connector corpus to
		// have an alarm for (a freshly-seeded vault).
		{Name: "sources_config", OK: enabledSourceCount(sources) > 0 || !vaultHasConnectorMemories(cfg), Critical: true},
		{Name: "tokens_disjoint_from_vault", OK: disjointRealPaths(cfg.VaultDir, tokenDir), Critical: true},
		// Only ciphertext belongs in a share staging repo; plaintext markdown
		// there means something is wrong with the export path or the user
		// hand-placed files where `git add -A` will publish them.
		{Name: "share_staging_clean", OK: shareStagingClean(cfg, shares.Publishes), Critical: false},
		// Critical because a corrupt registry fails EVERY search/think once it
		// exists — doctor must not report healthy while recall is down.
		{Name: "shares_registry_readable", OK: sharesErr == nil, Critical: true},
		// Mirrors tokens_disjoint_from_vault: the age identity and decrypted
		// share corpora inside the vault would ride `mora backup`/git-sync.
		{Name: "share_disjoint_from_vault", OK: shareGuardPaths(cfg) == nil, Critical: true},
	}
	// Per-source freshness (HEALTH-01/-03): one critical check per enabled
	// connector instance, so an enabled-but-never-synced/stale/failed source
	// makes `.healthy` false — not just a digest heading nobody reads.
	srcHealth := sourceHealthAll(cfg, now)
	for _, h := range srcHealth {
		checks = append(checks, doctorCheck{Name: "source_fresh:" + h.Key, OK: h.State == healthFresh, Critical: true})
		// The user can choose a few chats on purpose, so this warns and does not fail.
		if h.Chats != nil {
			checks = append(checks, doctorCheck{Name: "chat_coverage:" + h.Key, OK: !h.Chats.MostLeftOut(), Critical: false})
		}
	}

	// Gate 2 index arm (HEALTH-03 completion / HEALTH-09/-12 exposure): the index is
	// a derived corpus that can die silently while every source is fresh, so its
	// state and embedder provenance are critical checks — a stale source timestamp
	// can never mask an older/degraded index.
	idxH := indexHealthOf(cfg, now)
	// refreshing passes: search is current and the in-flight work is tracked by
	// markers that turn dirty if it stops (indexHealthOf rule 4).
	checks = append(checks, doctorCheck{Name: "index_fresh", OK: idxH.State == idxFresh || idxH.State == idxRefreshing, Critical: true})
	checks = append(checks, doctorCheck{Name: "index_embedder", OK: idxH.Embedder.Match, Critical: true})
	activities := operationActivities(cfg, now, operationProcessAlive)
	for _, a := range activities {
		checks = append(checks, doctorCheck{Name: "operation_healthy:" + string(a.Kind) + ":" + a.RunID, OK: operationActivityHealthy(a), Critical: true})
	}
	// ▸R per source TYPE with a corpus but no ENABLED instance: the zero-sources
	// case is the extreme; the realistic one is disabling ONE connector and silently
	// losing its alarm while the others keep doctor green.
	for _, typ := range disabledCorpusTypes(cfg, sources) {
		checks = append(checks, doctorCheck{Name: "source_disabled_with_corpus:" + typ, OK: false, Critical: true})
	}
	// B1a content manifest — the O(vault) recompute runs only OUTSIDE --pulse (we
	// already returned above for --pulse) and never on the MCP hot path. Absent =>
	// unverified (non-critical, so a legacy index does not redden every first
	// doctor); present+mismatch => the index provably does not reflect the vault
	// (critical).
	mOK, mCritical := indexMatchesVault(cfg)
	checks = append(checks, doctorCheck{Name: "index_matches_vault", OK: mOK, Critical: mCritical})

	// PR 4 (HEALTH-11): producer liveness flips PR 1's fail-open contract. With no
	// expectation present the slice is empty, so a user who scheduled nothing is not
	// nagged; once a producer is declared/scheduled/adopted, a silence past 2× its
	// interval fails this critical check — a healthy vault and clean index can no
	// longer report green while nothing has consumed them.
	prodHealth := producerHealthAll(cfg, now)
	for _, p := range prodHealth {
		name := "producer_live:" + p.Name
		if p.Subject == producerHealthSubjectLedger {
			name = "producer_ledger_readable"
		}
		checks = append(checks, doctorCheck{Name: name, OK: p.State == prodFresh, Critical: true})
	}
	// E3 consumer-side detector: if the user demonstrably uses the brief surface (a
	// dated artifact exists) but the newest is older than 2× the daily cadence, the
	// surface is stale even if no producer was ever registered.
	if aOK, present := briefArtifactFresh(cfg, now); present {
		checks = append(checks, doctorCheck{Name: "brief_artifact_fresh", OK: aOK, Critical: true})
	}

	// Packet H4: one critical share_fresh:<name> check per subscription (never/
	// unreadable fail closed; a `failed` share still serves its last-good head but
	// is surfaced for investigation). The Index arm carries the per-share sub-arm.
	shareHealth := shareHealthAll(cfg, now)
	for _, sh := range shareHealth {
		// A pull in progress keeps serving a verified committed generation.
		checks = append(checks, doctorCheck{Name: "share_fresh:" + sh.Name, OK: sh.State == healthFresh || sh.State == shareRefreshing, Critical: true})
	}
	idxH.Shares = shareIndexHealthAll(cfg, now)

	// Agent profile remote-default relaxations (#539): advisory only. Loosening
	// raw_sources / write=open / delete_memory is intentional, but Doctor must
	// name every active profile that does so. A missing agents.json is fine
	// (no profiles); a corrupt store is a non-critical warn.
	agentRelax, agentStoreErr := collectAgentRemoteRelaxations(cfg)
	if agentStoreErr != nil {
		agentRelax = []agentRemoteRelaxation{}
		checks = append(checks, doctorCheck{Name: "agents_store_readable", OK: false, Critical: false})
	}
	for _, r := range agentRelax {
		checks = append(checks, doctorCheck{Name: "agent_remote_defaults:" + r.Name, OK: false, Critical: false})
	}
	// A proposal queue that cannot be read is a failed read, not "0 pending".
	pendingProposals, pendingErr := pendingMCPProposalCount(cfg)
	if pendingErr != nil {
		checks = append(checks, doctorCheck{Name: "mcp_proposals_readable", OK: false, Critical: false})
	}

	// Whole-product storage accountant (Packet H3b): doctor's storage_status and
	// share admission measure the same footprint. A walk/stat failure is a critical
	// `unknown`, never a silent undercount. This MUST precede the `healthy` collapse
	// below so its critical check is actually counted.
	used, storageErr := productStorageBytes(cfg)
	var st string
	if storageErr != nil {
		st = "unknown"
		used = 0
		checks = append(checks, doctorCheck{Name: "storage_status", OK: false, Critical: true})
	} else {
		st = storageStatus(used)
	}

	healthy := true
	for _, c := range checks {
		if c.Critical && !c.OK {
			healthy = false
		}
	}

	tentativeSaved, tentativeHeld, tentativeErr := unreviewedAgentNoteCounts(ctx, cfg)

	gitSync := false
	if _, err := os.Stat(filepath.Join(cfg.VaultDir, ".git")); err == nil {
		gitSync = true
	}

	if *jsonOut {
		observed, diagnoses := buildDoctorDiagnostics(checks, srcHealth, now)
		repairPlan := []doctorRepairAction{}
		verification := []doctorVerification{}
		var repairErr error
		if *repair {
			repairPlan = planDoctorRepairs(checks, cfg, tokenDir, now)
			if !*dryRun {
				verification, repairErr = applyDoctorRepairs(ctx, cfg, repairPlan)
			}
		}
		rep := doctorReport{
			Healthy:            healthy,
			Checks:             checks,
			StorageBytes:       used,
			StorageStatus:      st,
			GitSyncConfigured:  gitSync,
			SharePublishes:     len(shares.Publishes),
			ShareSubscriptions: len(shares.Subscriptions),
			Version:            BuildVersion,
			Platform:           runtimeGOOS(),
			Sources:            srcHealth,
			Index:              idxH,
			Activities:         activities,
			StampCoverage:      doctorStampCoverage(ctx, cfg),
			// The typed producer arm, not PR 1's empty placeholder: with it hardcoded
			// empty, `doctor --json` reported "producers": [] while its own
			// producer_live:* checks were failing — the report contradicted the checks
			// computed three lines above it, and the documented live proof
			// (`doctor --json | jq '.producers[]'`) could never show anything.
			Producers: prodHealth,
			Observed:  observed, Diagnosis: diagnoses,
			Repairable: hasSafeDoctorRepair(repairPlan), RepairPlan: repairPlan, Verification: verification,
			AgentRelaxations:    agentRelax,
			PendingMCPProposals: pendingProposals,
			TentativeMemories:   tentativeSaved,
			LastGiven:           lastGiven(cfg),
		}
		if rec, present, _ := readBlockRecord(cfg); present {
			rep.RebuildBlock = &rec
		}
		// The envelope MERGES into doctorReport, so every field the report
		// carried before keeps its name, type, and top-level position. Phase 3
		// adds observed/diagnosis/repairable/repair_plan/verification and Phase 7
		// adds the freshness fields ON TOP of this shape: additions are MINOR and
		// need no schema_version bump; removing or retyping a field requires one.
		if err := emitReceipt(stdout, "mora.doctor.report", 1, rep); err != nil {
			return err
		}
		if repairErr != nil {
			return repairErr
		}
		// --strict's return path is deliberately untouched: an unhealthy report
		// still exits 1, the shipped contract Plan 01-06's checkpoint reaffirmed.
		if *strict && !healthy {
			return fmt.Errorf("doctor: %s", doctorFailSummary(checks))
		}
		return nil
	}

	sty := newStyler(stdout, false)
	if looksSynced(tokenDir) {
		fmt.Fprintf(stdout, "%s token dir looks like a synced location: %s\n", sty.warn("warn"), tokenDir)
	}
	for _, c := range checks {
		if c.OK {
			fmt.Fprintf(stdout, "%s %s\n", sty.ok("ok  "), c.Name)
		} else {
			fmt.Fprintf(stdout, "%s %s\n", sty.warn("warn"), c.Name)
		}
	}
	for _, h := range srcHealth {
		if h.Chats != nil {
			fmt.Fprintf(stdout, "     %s\n", chatCoverageLine(h))
		}
		if h.State == healthFresh {
			continue
		}
		fmt.Fprintf(stdout, "     %s\n", sourceHealthDetailLine(h, now))
	}
	for _, a := range activities {
		fmt.Fprintf(stdout, "     operation %-13s %-9s run=%s phase=%s started=%s heartbeat=%s items=%d files=%d errors=%d\n",
			a.Kind, a.State, a.RunID, a.Phase, a.StartedAt, a.LastHeartbeat,
			a.Counts.Items, a.Counts.Files, a.Counts.Errors)
		// A permanently-red owner_abandoned receipt gets the same treatment as every
		// other unresolvable condition in this file: cause, data impact, and the exact
		// command that resolves it. Printing is read-only; nothing here mutates.
		// Terminal failed only — no production path pairs owner_abandoned with a
		// running/stalled state, and a hand-edited record must not be told its owner
		// died when the receipt still claims to be live.
		if a.State == operationFailed && a.FailureCode == operation.FailureOwnerAbandoned {
			for _, line := range abandonedIngestRecoveryLines(a) {
				fmt.Fprintf(stdout, "     %s\n", line)
			}
		}
	}
	if rec, present, _ := readBlockRecord(cfg); present {
		fmt.Fprintf(stdout, "%s index_rebuild BLOCKED (%s; vault %s, index held %d) — fix vault_dir in config.toml then `mora index rebuild`; `--force` only if the current vault is correct (it discards the %d indexed memories)\n",
			sty.warn("warn"), rec.Reason, rec.VaultDir, rec.OldCount, rec.OldCount)
	}
	prefix := sty.ok("ok  ")
	if st != "ok" {
		prefix = sty.warn("warn")
	}
	fmt.Fprintf(stdout, "%s storage %s used (target ≤ %s, ceiling %s)\n",
		prefix, formatBytes(used), formatBytes(storageTargetBytes), formatBytes(storageCeilingBytes))
	if st == "over" {
		fmt.Fprintf(stdout, "     over the %s ceiling — consider pruning old sources or narrowing backfill windows (--since-days).\n", formatBytes(storageCeilingBytes))
	}
	// Git-sync disclosure (issue #6): if the vault is a git repo, it can leave the
	// device on push — qualify the zero-egress posture loudly and honestly.
	if gitSync {
		fmt.Fprintf(stdout, "%s vault git-sync is configured — the vault LEAVES THIS DEVICE on `mora sync git`\n", sty.warn("warn"))
		fmt.Fprintln(stdout, "     it contains decoded iMessages + Gmail in plaintext; ensure the remote is PRIVATE + user-controlled.")
	}
	// Share egress disclosure: qualify the zero-egress posture for every
	// configured publish, mirroring the git-sync disclosure above.
	for _, p := range shares.Publishes {
		fmt.Fprintf(stdout, "%s share %q publishes scope %s (age-encrypted to %d recipient key(s)) on `mora share push`\n",
			sty.warn("warn"), p.Name, p.Scope, len(p.Recipients))
		fmt.Fprintln(stdout, "     ciphertext only, but keep the remote PRIVATE + user-controlled.")
	}
	// Agent profile remote-default relaxations (#539): name every active profile
	// that loosens hide-raw / propose-writes / deny-deletion. Advisory only.
	if agentStoreErr != nil {
		fmt.Fprintf(stdout, "%s agents store unreadable: %v\n", sty.warn("warn"), agentStoreErr)
	}
	if pendingErr != nil {
		fmt.Fprintf(stdout, "%s MCP proposal queue unreadable: %v\n", sty.warn("warn"), pendingErr)
	}
	for _, r := range agentRelax {
		fmt.Fprintf(stdout, "%s agent profile %q relaxes remote defaults: %s\n",
			sty.warn("warn"), r.Name, strings.Join(r.Relaxations, ", "))
	}
	// Google auth recency: tokens last weeks so a reauth is rare and invisible —
	// surface "last authed / how long ago" per connected account so the user can
	// tell at a glance when they last signed in.
	printGoogleAuthRecency(cfg, stdout, now)
	// The shared notice replaces the held-only warning; the old line stays as
	// the fallback when the notice cannot be computed.
	if notice := reviewNoticeText(tentativeSaved, tentativeHeld, tentativeErr); notice != "" {
		fmt.Fprintf(stdout, "%s %s\n", sty.warn("warn"), notice)
	} else if pendingProposals > 0 {
		fmt.Fprintf(stdout, "%s %d agent write(s) pending in the MCP proposal queue — review with `mora mcp proposals list`, approve with `mora mcp proposals approve <id>`\n", sty.warn("warn"), pendingProposals)
	}
	// iMessage readiness prints in a dedicated ORDERED block so the Full Disk
	// Access guidance reads top-to-bottom (Surface 3).
	for _, source := range sources {
		if source.Type == "imessage" && source.IsEnabled() {
			printIMessageReadiness(cfg, stdout, false)
			break
		}
	}
	for _, source := range sources {
		if source.Type == "whatsapp" && source.IsEnabled() {
			printWhatsAppReadiness(cfg, stdout)
			break
		}
	}
	if *strict && !healthy {
		return fmt.Errorf("doctor: %s", doctorFailSummary(checks))
	}
	return nil
}

// printGoogleAuthRecency reports, per connected Google account, when the user
// last completed an auth/reauth (recorded by google.SaveToken). Connected
// accounts are the token files in the tokens dir — one per account, the same
// derivation google.LastAuth uses (filename minus ".json", with "google" being
// the default/legacy account).
//
// A missing auth-history row is NOT the same as a broken credential: tokens
// created before auth-history recording can still authorize successful syncs.
// When history is absent, doctor looks at same-account source activity and
// distinguishes "legacy credential with observed activity" from "no evidence"
// and from a real authorization failure — without inventing an interactive-auth
// timestamp or treating token-file presence alone as proof of authorization.
func printGoogleAuthRecency(cfg Config, stdout io.Writer, now time.Time) {
	tokenDir := filepath.Join(cfg.ConfigDir, "tokens")
	entries, err := os.ReadDir(tokenDir)
	if err != nil {
		return // no tokens dir yet => nothing connected
	}
	var accounts []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		accounts = append(accounts, strings.TrimSuffix(name, ".json"))
	}
	sort.Strings(accounts) // deterministic order
	sty := newStyler(stdout, false)
	for _, account := range accounts {
		lineOK, msg := googleAuthRecencyStatus(cfg, tokenDir, account, now)
		prefix := sty.warn("warn")
		if lineOK {
			prefix = sty.ok("ok  ")
		}
		fmt.Fprintf(stdout, "%s google auth (%s): %s\n", prefix, account, msg)
	}
}

// googleSourceAccountFromTokenAccount maps a token-basename account
// ("google", "google-work") to the Source.Account label ("", "work"). ok is
// false when the basename is not a known Google token naming — prefer unknown
// over inventing a cross-account mapping.
func googleSourceAccountFromTokenAccount(tokenAccount string) (string, bool) {
	if tokenAccount == "google" {
		return "", true
	}
	if strings.HasPrefix(tokenAccount, "google-") {
		label := strings.TrimPrefix(tokenAccount, "google-")
		if label == "" {
			return "", false
		}
		return label, true
	}
	return "", false
}

// googleAuthEvidence is same-account sync evidence consulted when auth-history
// has no row (or is unreadable). It never fabricates an interactive-auth time.
type googleAuthEvidence struct {
	unauthorized   bool
	freshSuccessAt time.Time
	staleSuccessAt time.Time
}

// observeGoogleAuthEvidence inspects gmail/calendar SyncStatus rows whose
// Source.Account matches the token account. One account never validates another.
// A recent LastSuccessAt within the connector freshness window counts as
// observable activity even when a later non-auth error marked the source failed;
// connector.unauthorized still wins as a real auth failure.
func observeGoogleAuthEvidence(cfg Config, tokenAccount string, now time.Time) googleAuthEvidence {
	label, mapped := googleSourceAccountFromTokenAccount(tokenAccount)
	if !mapped {
		return googleAuthEvidence{}
	}
	sources, err := loadSources(cfg)
	if err != nil {
		// Prefer unknown over false healthy when the source registry is unreadable.
		return googleAuthEvidence{}
	}
	var ev googleAuthEvidence
	var bestFresh, bestAny time.Time
	for _, s := range sources {
		if (s.Type != "gmail" && s.Type != "calendar") || s.Account != label {
			continue
		}
		h := sourceHealthFor(cfg, s, healthInstanceKeyForSource(s), now)
		if h.ErrorCode == errCodeConnectorUnauthorized {
			ev.unauthorized = true
		}
		if h.LastSuccessAt == "" {
			continue
		}
		t, perr := time.Parse(time.RFC3339, h.LastSuccessAt)
		if perr != nil {
			continue
		}
		if t.After(bestAny) {
			bestAny = t
		}
		age := now.Sub(t)
		if age < 0 {
			age = 0
		}
		if age <= healthpkg.Threshold(s.Type) && t.After(bestFresh) {
			bestFresh = t
		}
	}
	if !bestFresh.IsZero() {
		ev.freshSuccessAt = bestFresh
	} else if !bestAny.IsZero() {
		ev.staleSuccessAt = bestAny
	}
	return ev
}

// googleAuthRecencyStatus returns whether the doctor line is ok (vs warn) and
// the message body after "google auth (<account>):". Pure over cfg/tokenDir/now
// so tests can pin the clock and fixtures without live OAuth.
func googleAuthRecencyStatus(cfg Config, tokenDir, account string, now time.Time) (ok bool, msg string) {
	at, found, err := google.LastAuthStrict(tokenDir, account)
	ev := observeGoogleAuthEvidence(cfg, account, now)

	if err != nil {
		// History present but unreadable: tell the truth; do not invent an auth
		// time and do not push reauth solely because the ledger could not be read.
		switch {
		case ev.unauthorized:
			return false, "auth history unreadable; authorization failed — run `mora connect google`"
		case !ev.freshSuccessAt.IsZero():
			return false, fmt.Sprintf("auth history unreadable; recent successful sync observed %s (credential appears active)",
				humanizeAgo(now.Sub(ev.freshSuccessAt)))
		case !ev.staleSuccessAt.IsZero():
			return false, fmt.Sprintf("auth history unreadable; last successful sync was %s (stale)",
				humanizeAgo(now.Sub(ev.staleSuccessAt)))
		default:
			return false, "auth history unreadable; credential state unknown"
		}
	}

	if found && ev.unauthorized {
		return false, fmt.Sprintf("last authed %s (%s); authorization failed — run `mora connect google`", at.Format(time.RFC3339), humanizeAgo(now.Sub(at)))
	}
	if found {
		return true, fmt.Sprintf("last authed %s (%s)", at.Format(time.RFC3339), humanizeAgo(now.Sub(at)))
	}

	// No recorded auth event for this account.
	switch {
	case ev.unauthorized:
		return false, "no recorded auth history; authorization failed — run `mora connect google`"
	case !ev.freshSuccessAt.IsZero():
		// Legacy credential: history unavailable, but same-account sync provides
		// recent activity evidence, not a live authorization probe. Do NOT advise reauthorization.
		return true, fmt.Sprintf("no recorded auth history (legacy credential); recent successful sync observed %s",
			humanizeAgo(now.Sub(ev.freshSuccessAt)))
	case !ev.staleSuccessAt.IsZero():
		return false, fmt.Sprintf("no recorded auth history; last successful sync was %s (stale) — run `mora sync google` to verify",
			humanizeAgo(now.Sub(ev.staleSuccessAt)))
	default:
		// Token file present is not proof of authorization, and inventing an
		// interactive-auth date is forbidden. Stay distinct from auth_failed.
		return false, "no recorded auth history; no successful sync observed for this account"
	}
}

// humanizeAgo renders a duration as a coarse "N <unit> ago" string for the
// doctor auth line. Sub-day durations collapse to hours/minutes so a fresh
// reauth doesn't read as "0 days ago".

// printIMessageReadiness probes and prints the three iMessage readiness checks plus
// the Full Disk Access guidance per UI-SPEC Surface 3 (IMSG-08). The FDA signal is a
// REAL read probe (imessage.ProbeReadable — open+read one row), never os.Stat: a
// present-but-unreadable chat.db is exactly the FDA-denied case. setupVariant points
// the recovery loop's final step all the way to data (`mora sync imessage`) when shown
// inline during `connectors setup`. Returns true only when all three checks pass.
