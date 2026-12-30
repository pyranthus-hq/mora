package mora

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/pyranthus-hq/mora/internal/leasefile"
	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memoryfile"
)

const frictionArg = "friction_record"

type frictionRecord struct {
	Kind         string `json:"kind,omitempty"`
	SourceID     string `json:"source_id,omitempty"`
	ReportID     string `json:"report_id,omitempty"`
	At           string `json:"at"`
	Author       string `json:"author"`
	Source       string `json:"source"`
	Evidence     string `json:"evidence,omitempty"`
	Symptom      string `json:"symptom,omitempty"`
	Expected     string `json:"expected,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Outcome      string `json:"outcome,omitempty"`
	AppliesWhen  string `json:"applies_when,omitempty"`
	RunUnblocked *bool  `json:"run_unblocked,omitempty"`
	DefectOpen   *bool  `json:"defect_open,omitempty"`
	// Later additions. All are optional, so older records still load and
	// render to the same bytes.
	Category        string   `json:"category,omitempty"`
	Signature       string   `json:"signature,omitempty"`
	Task            string   `json:"task,omitempty"`
	Environment     string   `json:"environment,omitempty"`
	MoreEvidence    []string `json:"more_evidence,omitempty"`
	EvidenceOmitted int      `json:"evidence_omitted,omitempty"`
}

type frictionPacket struct {
	Scope      string           `json:"scope"`
	Report     frictionRecord   `json:"report"`
	Recoveries []frictionRecord `json:"recoveries"`
}

var frictionRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,159}$`)

// frictionLocalRef is a typed local reference. Unlike an opaque label it can
// hold a path, so it can have spaces and slashes.
var frictionLocalRef = regexp.MustCompile(`^(mora|event|task|git|file|session):\S`)
var frictionSignature = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/-]{0,119}$`)
var frictionReportID = regexp.MustCompile(`^mem_friction_report_[0-9a-f]{32}$`)
var frictionFeedbackID = regexp.MustCompile(`^feedback-[0-9a-f]{16}$`)
var frictionRecoveryID = regexp.MustCompile(`^recovery-[0-9a-f]{16,64}$`)

// frictionToolingScope is the one scope every project shares, and only friction
// records reach it: a broken shared tool is the same problem in each project.
const frictionToolingScope = "project:tooling"

const frictionMaxEvidence = 8

var frictionCategories = []string{"tool", "retrieval", "memory", "docs", "config", "workflow"}

func validFrictionEvidence(s string) bool {
	return frictionRef.MatchString(s) || (len(s) <= 500 && frictionLocalRef.MatchString(s) && !frictionUnprintable(s))
}

func frictionUnprintable(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool { return unicode.IsControl(c) || unicode.Is(unicode.Cf, c) })
}

func decodeFriction(r io.Reader, target any) error {
	const maxBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxBytes {
		return errors.New("friction JSON exceeds 64 KiB")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single bounded JSON value")
	}
	return nil
}

func validFrictionScope(scope string) bool {
	return strings.HasPrefix(scope, "project:") && len(scope) > len("project:") && memoryfile.ValidateWriteScope(scope) == nil
}

func frictionMemory(args map[string]any, raw string) (Memory, error) {
	scope := strArg(args, "scope", "")
	if !validFrictionScope(scope) {
		return Memory{}, errors.New("friction requires a project scope")
	}
	var r frictionRecord
	if err := decodeFriction(strings.NewReader(raw), &r); err != nil {
		return Memory{}, err
	}
	m, err := r.memory(scope)
	if err != nil {
		return Memory{}, err
	}
	if strArg(args, "title", "") != m.Title || strArg(args, "text", "") != m.Text ||
		strArg(args, "type", "") != m.Type || strArg(args, "source", "") != m.Source {
		return Memory{}, errors.New("friction proposal fields differ from the record")
	}
	return m, nil
}

func (r frictionRecord) memory(scope string) (Memory, error) {
	if _, err := time.Parse(time.RFC3339, r.At); err != nil {
		return Memory{}, errors.New("friction requires an RFC3339 observation date")
	}
	if !frictionRef.MatchString(r.Author) || !frictionRef.MatchString(r.Source) ||
		(r.Evidence != "" && !validFrictionEvidence(r.Evidence)) {
		return Memory{}, errors.New("author, source and evidence must be short opaque references; evidence can also be a file:, git:, task:, event:, mora: or session: reference")
	}
	if (len(r.MoreEvidence) > 0 && r.Evidence == "") || len(r.MoreEvidence) >= frictionMaxEvidence || r.EvidenceOmitted < 0 ||
		slices.ContainsFunc(r.MoreEvidence, func(s string) bool { return !validFrictionEvidence(s) }) {
		return Memory{}, fmt.Errorf("friction takes at most %d evidence references", frictionMaxEvidence)
	}
	if r.Category != "" && !slices.Contains(frictionCategories, r.Category) {
		return Memory{}, fmt.Errorf("friction category must be one of %s", strings.Join(frictionCategories, ", "))
	}
	if r.Signature != "" && !frictionSignature.MatchString(r.Signature) {
		return Memory{}, errors.New("friction signature must be a short key without spaces")
	}
	for _, s := range []string{r.Symptom, r.Expected, r.Summary, r.AppliesWhen, r.Task, r.Environment} {
		if len(s) > 900 || frictionUnprintable(s) {
			return Memory{}, errors.New("friction text must be a short single line")
		}
	}
	var title, body string
	switch r.Kind {
	case "report":
		if strings.TrimSpace(r.Symptom) == "" ||
			r.ReportID != "" || r.Summary != "" || r.Outcome != "" || r.AppliesWhen != "" ||
			r.RunUnblocked != nil || r.DefectOpen != nil ||
			(r.SourceID != "" && !frictionFeedbackID.MatchString(r.SourceID)) {
			return Memory{}, errors.New("report requires a symptom and takes no recovery fields")
		}
		title = r.Symptom
		body = "Symptom: " + r.Symptom
		if r.Expected != "" {
			body += "\nExpected: " + r.Expected
		}
	case "recovery":
		if !frictionReportID.MatchString(r.ReportID) ||
			strings.TrimSpace(r.Summary) == "" || strings.TrimSpace(r.AppliesWhen) == "" ||
			r.Evidence == "" || r.Symptom != "" || r.Expected != "" || r.Category != "" || r.Signature != "" ||
			(r.SourceID != "" && !frictionRecoveryID.MatchString(r.SourceID)) ||
			(r.Outcome != "worked" && r.Outcome != "failed" && r.Outcome != "counterexample") {
			return Memory{}, errors.New("recovery requires a report ID, summary, applicability, evidence and outcome, and takes no report fields")
		}
		title = "Friction recovery: " + r.Outcome
		body = fmt.Sprintf("Summary: %s\nApplies when: %s", r.Summary, r.AppliesWhen)
		if r.RunUnblocked != nil {
			body += fmt.Sprintf("\nRun unblocked: %t", *r.RunUnblocked)
		}
		if r.DefectOpen != nil {
			body += fmt.Sprintf("\nDefect still open: %t", *r.DefectOpen)
		}
	default:
		return Memory{}, errors.New("invalid friction record kind")
	}
	if r.SourceID == "" && r.Evidence == "" {
		return Memory{}, errors.New("native friction requires an evidence reference")
	}
	body += fmt.Sprintf("\nAuthor: %s\nObserved: %s\nEvidence: %s", r.Author, r.At, r.Evidence)
	for _, ref := range r.MoreEvidence {
		body += "\nEvidence: " + ref
	}
	if r.EvidenceOmitted > 0 {
		body += fmt.Sprintf("\nEvidence left out: %d reference(s) that a safety check refused", r.EvidenceOmitted)
	}
	for _, f := range [][2]string{{"Category", r.Category}, {"Repeat key", r.Signature}, {"Task", r.Task}, {"Environment", r.Environment}} {
		if f[1] != "" {
			body += "\n" + f[0] + ": " + f[1]
		}
	}
	if r.SourceID != "" {
		body += "\nDrona source ID: " + r.SourceID
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return Memory{}, err
	}
	if _, redacted := redactProposalText(title + "\n" + body + "\n" + r.Source + "\n" + string(raw)); redacted {
		return Memory{}, errors.New("redact credential-like values before recording friction")
	}
	return Memory{Scope: scope, Type: "fact", Title: title, Text: body, Source: r.Source,
		CreatedAt: r.At, Meta: map[string]any{frictionArg: string(raw)}}, nil
}

func frictionID(scope, kind, identity string) string {
	hash := sha256.Sum256([]byte(scope + "\x00" + kind + "\x00" + identity))
	return fmt.Sprintf("mem_friction_%s_%x", kind, hash[:16])
}

func (r frictionRecord) args(scope string) (map[string]any, error) {
	m, err := r.memory(scope)
	if err != nil {
		return nil, err
	}
	return map[string]any{"scope": scope, "type": m.Type, "title": m.Title, "text": m.Text,
		"source": m.Source, frictionArg: m.Meta[frictionArg]}, nil
}

func frictionFromMemory(m Memory) (frictionRecord, error) {
	raw, ok := m.Meta[frictionArg].(string)
	if !ok {
		return frictionRecord{}, errors.New("missing friction metadata")
	}
	var r frictionRecord
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return frictionRecord{}, err
	}
	return r, nil
}

func frictionAt(cfg Config, scope, id string) (Memory, bool, error) {
	m := Memory{Scope: scope, ID: id}
	path, err := memoryPath(cfg, m)
	if err != nil {
		return m, false, err
	}
	m, err = parseVaultMemory(cfg, path)
	if errors.Is(err, os.ErrNotExist) {
		return m, false, nil
	}
	if err != nil {
		return m, false, err
	}
	if m.Scope != scope || m.ID != id {
		return m, false, errors.New("friction record does not match its project or ID")
	}
	return m, true, nil
}

func validateFrictionParent(cfg Config, m Memory) error {
	if m.Meta[frictionArg] == nil {
		return nil
	}
	r, err := frictionFromMemory(m)
	if err != nil || r.Kind != "recovery" {
		return err
	}
	parent, found, err := frictionAt(cfg, m.Scope, r.ReportID)
	if err != nil {
		return err
	}
	if found {
		record, err := frictionFromMemory(parent)
		if err == nil && record.Kind == "report" {
			return nil
		}
	}
	return errors.New("approve or save the original friction report in this project first")
}

const frictionUsage = `usage: mora friction log "PROBLEM" [--kind K] [--expected T] [--task T] [--signature KEY] [--evidence-ref REF]...
       mora friction recover REPORT-ID --outcome worked|failed|counterexample --summary T --applies-when T --evidence-ref REF...
       mora friction log|recover [--category K] [--signature KEY] < record.json
       mora friction recall QUERY|ID
       mora friction repeats [--since 14d]
       mora friction import < packet.json | mora friction import --drona DIR
       mora friction undo [RUN-ID [--apply]]
Each takes --scope project:name. A bound folder uses its own project, or project:tooling for a shared tool.`

// frictionFlags holds what the friction subcommands read from their arguments.
type frictionFlags struct {
	scope, kind, category, signature, expected, task, environment string
	outcome, summary, appliesWhen, reporter, since, drona         string
	evidence                                                      []string
	apply                                                         bool
	args                                                          []string
}

func parseFrictionFlags(cmd string, argv []string, stderr io.Writer) (frictionFlags, error) {
	var f frictionFlags
	fs := flag.NewFlagSet("friction "+cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&f.scope, "scope", "", "project scope (required outside a bound project)")
	fs.Bool("json", true, "emit versioned JSON")
	evidence := func(s string) error { f.evidence = append(f.evidence, s); return nil }
	switch cmd {
	case "log", "recover":
		fs.StringVar(&f.task, "task", "", "the task the problem happened in")
		fs.StringVar(&f.environment, "environment", "", "where it happened")
		fs.StringVar(&f.reporter, "reporter", "agent", "who writes the record")
		fs.Func("evidence-ref", "evidence reference (repeatable)", evidence)
		fs.Func("source", "same as --evidence-ref", evidence)
		if cmd == "log" {
			fs.StringVar(&f.kind, "kind", "", "category; also takes stale-memory, duplicate and other")
			fs.StringVar(&f.category, "category", "", strings.Join(frictionCategories, ", "))
			fs.StringVar(&f.signature, "signature", "", "stable key that repeats of this problem share")
			fs.StringVar(&f.expected, "expected", "", "the outcome you needed")
		} else {
			fs.StringVar(&f.outcome, "outcome", "", "worked, failed or counterexample")
			fs.StringVar(&f.summary, "summary", "", "what happened")
			fs.StringVar(&f.appliesWhen, "applies-when", "", "conditions of the fix")
		}
	case "repeats":
		fs.StringVar(&f.since, "since", "", "only reports from this far back: 14d, 24h or 2026-11-01")
	case "import":
		fs.StringVar(&f.drona, "drona", "", "read this Drona store in place of a packet on stdin")
	case "undo":
		fs.BoolVar(&f.apply, "apply", false, "remove the records; without it, only list them")
	}
	// Flags can come before or after the text, as in Drona's commands.
	for {
		if err := fs.Parse(argv); err != nil {
			return f, err
		}
		if fs.NArg() == 0 {
			break
		}
		f.args = append(f.args, fs.Arg(0))
		argv = fs.Args()[1:]
	}
	if f.kind != "" {
		if f.category != "" {
			return f, errors.New("give --kind or --category, not both")
		}
		category, err := frictionCategoryOf(f.kind)
		if err != nil {
			return f, err
		}
		f.category = category
	}
	return f, nil
}

// frictionCategoryOf maps a kind of Drona's wound command to a category. Kinds
// with no category of their own lose detail: "other" gives none.
func frictionCategoryOf(kind string) (string, error) {
	switch kind {
	case "stale-memory", "duplicate":
		return "memory", nil
	case "other":
		return "", nil
	}
	if !slices.Contains(frictionCategories, kind) {
		return "", fmt.Errorf("unknown friction kind %q", kind)
	}
	return kind, nil
}

var errFrictionScope = errors.New("friction requires the current bound project, project:tooling, or an explicit project from an unbound folder")

// frictionScope picks the scope a friction command acts on. A bound folder has
// its own project and, for friction only, the shared tooling scope.
func frictionScope(cfg Config, explicit string) (scope string, bound bool, err error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", false, err
	}
	scope, _, bound, err = lookupProject(cfg, dir)
	if err != nil {
		return "", false, err
	}
	if !bound || explicit == frictionToolingScope {
		scope = explicit
	}
	if !validFrictionScope(scope) || (explicit != "" && explicit != scope) {
		return "", bound, errFrictionScope
	}
	return scope, bound, nil
}

// frictionReach is the set of scopes an import or an undo may touch: the bound
// project and the tooling, or the project that explicit names. From an unbound
// folder without a name it is nil, every scope. A failed lookup is an error, so
// it can never widen the reach.
func frictionReach(cfg Config, explicit string) ([]string, error) {
	scope, bound, err := frictionScope(cfg, explicit)
	if err == nil {
		return frictionScopes(scope), nil
	}
	if errors.Is(err, errFrictionScope) && !bound && explicit == "" {
		return nil, nil
	}
	return nil, err
}

// frictionScopes is what a reader of scope sees: that project and the tooling.
func frictionScopes(scope string) []string {
	if scope == frictionToolingScope {
		return []string{scope}
	}
	return []string{scope, frictionToolingScope}
}

func cmdFriction(ctx context.Context, argv []string, stdout, stderr io.Writer, stdin io.Reader) error {
	if len(argv) == 0 || argv[0] == "--help" || argv[0] == "help" {
		_, err := fmt.Fprintln(stdout, frictionUsage)
		return err
	}
	cmd := argv[0]
	var schema string
	switch cmd {
	case "log":
		schema = "mora.friction.log"
	case "recover":
		schema = "mora.friction.recover"
	case "import":
		schema = "mora.friction.import"
	case "recall":
		schema = "mora.friction.recall"
	case "repeats":
		schema = "mora.friction.repeats"
	case "undo":
		schema = "mora.friction.undo"
	default:
		return errors.New(frictionUsage)
	}
	f, err := parseFrictionFlags(cmd, argv[1:], stderr)
	if err != nil {
		return err
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if cmd == "undo" {
		result, err := undoFrictionRun(ctx, cfg, f, stderr)
		if err != nil {
			return err
		}
		return emitReceipt(stdout, schema, 1, result)
	}
	if cmd == "import" && f.drona != "" {
		defer drainReconcileOrWarn(stderr)
		result, err := importDronaStore(ctx, cfg, f)
		if err != nil {
			return err
		}
		return emitReceipt(stdout, schema, 1, result)
	}
	scope, _, err := frictionScope(cfg, f.scope)
	if err != nil {
		return err
	}
	switch {
	case cmd == "recall" && len(f.args) > 0:
		result, err := recallFriction(cfg, frictionScopes(scope), strings.Join(f.args, " "))
		if err != nil {
			return err
		}
		return emitReceipt(stdout, schema, 1, result)
	case cmd == "repeats" && len(f.args) == 0:
		result, err := repeatFriction(cfg, frictionScopes(scope), f.since)
		if err != nil {
			return err
		}
		return emitReceipt(stdout, schema, 1, result)
	case cmd == "recall", cmd == "repeats", len(f.args) > 1, cmd == "import" && len(f.args) != 0:
		return errors.New(frictionUsage)
	}
	policy := configMCPWritePolicy(cfg)
	if policy == mcpWritePolicyReadonly {
		return errors.New("friction mutation refused by read-only write policy")
	}
	defer drainReconcileOrWarn(stderr)
	if cmd == "import" {
		var packet frictionPacket
		if err := decodeFriction(stdin, &packet); err != nil {
			return err
		}
		if packet.Scope != scope {
			return errors.New("Drona packet scope must match the current project")
		}
		result, err := stageFrictionImport(cfg, packet)
		if err != nil {
			return err
		}
		return emitReceipt(stdout, schema, 1, result)
	}
	record, err := f.record(cmd, stdin)
	if err != nil {
		return err
	}
	if cmd == "recover" {
		// The report decides the scope, unless the caller named one.
		candidates := frictionScopes(scope)
		if f.scope != "" {
			candidates = []string{scope}
		}
		if scope, record.ReportID, err = findFrictionReport(cfg, candidates, record.ReportID); err != nil {
			return err
		}
	}
	args, err := record.args(scope)
	if err != nil {
		return err
	}
	m, err := record.memory(scope)
	if err != nil {
		return err
	}
	if err := validateFrictionParent(cfg, m); err != nil {
		return err
	}
	var result any
	ctx = withAgentCaller(ctx, "friction-cli")
	switch policy {
	case mcpWritePolicyOpen:
		result, err = mcpWriteMemory(ctx, cfg, args)
	case mcppkg.WritePolicyTentative:
		result, err = mcpWriteTentative(ctx, cfg, args)
	default:
		result, err = stageMCPWriteProposalHeld(cfg, args, record.Author, nil)
	}
	if err != nil {
		return err
	}
	if id := proposalIDOf(result); id != "" {
		result.(map[string]any)["memory_id"] = frictionID(scope, record.Kind, id)
	}
	return emitReceipt(stdout, schema, 1, result)
}

// record builds the record to save: from the text argument and flags, or from
// JSON on stdin with the flags on top.
func (f frictionFlags) record(cmd string, stdin io.Reader) (frictionRecord, error) {
	var r frictionRecord
	flat := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	if len(f.args) == 0 {
		if err := decodeFriction(stdin, &r); err != nil {
			return r, err
		}
		if r.SourceID != "" {
			return r, errors.New("use reviewed import for Drona records")
		}
	} else {
		r.Author, r.Source = f.reporter, "mora-friction"
		if cmd == "log" {
			r.Symptom = flat(f.args[0])
			if len(f.evidence) == 0 {
				ref, err := defaultFrictionEvidence()
				if err != nil {
					return r, err
				}
				f.evidence = []string{ref}
			}
		} else {
			r.ReportID = f.args[0]
		}
	}
	r.Kind = "report"
	if cmd == "recover" {
		r.Kind = "recovery"
	}
	if r.At == "" {
		r.At = time.Now().UTC().Format(time.RFC3339)
	}
	for _, o := range []struct {
		to   *string
		from string
	}{
		{&r.Category, f.category}, {&r.Signature, f.signature}, {&r.Expected, f.expected}, {&r.Task, f.task},
		{&r.Environment, f.environment}, {&r.Outcome, f.outcome}, {&r.Summary, f.summary}, {&r.AppliesWhen, f.appliesWhen},
	} {
		if v := flat(o.from); v != "" {
			*o.to = v
		}
	}
	for _, ref := range f.evidence {
		if r.Evidence == "" {
			r.Evidence = ref
		} else {
			r.MoreEvidence = append(r.MoreEvidence, ref)
		}
	}
	return r, nil
}

// defaultFrictionEvidence points at the agent session, or else at the folder.
func defaultFrictionEvidence() (string, error) {
	for _, key := range []string{"CODEX_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID"} {
		if id := os.Getenv(key); id != "" {
			return "session:" + id, nil
		}
	}
	dir, err := os.Getwd()
	return "file:" + dir, err
}

// findFrictionReport resolves a saved report by its Mora ID or its Drona ID in
// the first scope that has it.
func findFrictionReport(cfg Config, scopes []string, ref string) (scope, id string, err error) {
	for _, scope := range scopes {
		id := ref
		if frictionFeedbackID.MatchString(ref) {
			id = frictionID(scope, "report", ref)
		}
		if !frictionReportID.MatchString(id) {
			break
		}
		if _, found, err := frictionAt(cfg, scope, id); err != nil {
			return "", "", err
		} else if found {
			return scope, id, nil
		}
	}
	return "", "", errors.New("approve or save the original friction report in this project or project:tooling first")
}

func stageFrictionImport(cfg Config, packet frictionPacket) (any, error) {
	report := packet.Report
	report.Kind = "report"
	parent := frictionID(packet.Scope, report.Kind, report.SourceID)
	if !frictionFeedbackID.MatchString(report.SourceID) || len(packet.Recoveries) > 32 {
		return nil, errors.New("import requires a Drona feedback ID and at most 32 recoveries")
	}
	records := []frictionRecord{report}
	for _, r := range packet.Recoveries {
		if !frictionRecoveryID.MatchString(r.SourceID) {
			return nil, errors.New("import recovery requires its original Drona recovery ID")
		}
		r.Kind, r.ReportID = "recovery", parent
		records = append(records, r)
	}
	var args []map[string]any
	seen := map[string]bool{}
	for _, r := range records {
		if seen[r.SourceID] {
			return nil, errors.New("duplicate source ID in Drona packet")
		}
		seen[r.SourceID] = true
		a, err := r.args(packet.Scope)
		if err != nil {
			return nil, err
		}
		args = append(args, a)
	}
	results := make([]map[string]any, 0, len(records))
	err := leasefile.WithGuard(filepath.Join(cfg.StateDir, "friction-import"), func() error {
		pending, err := listMCPWriteProposals(cfg)
		if err != nil {
			return err
		}
		for i, r := range records {
			id := frictionID(packet.Scope, r.Kind, r.SourceID)
			found, exists, err := frictionAt(cfg, packet.Scope, id)
			if err != nil {
				return err
			}
			result := map[string]any{"source_id": r.SourceID, "memory_id": id}
			if exists {
				existing, err := frictionFromMemory(found)
				raw, _ := json.Marshal(existing)
				if err != nil || string(raw) != args[i][frictionArg] {
					return fmt.Errorf("Drona source %s conflicts with its saved record", r.SourceID)
				}
				result["status"] = "already_saved"
			} else {
				for _, p := range pending {
					if p.Arguments["scope"] != packet.Scope {
						continue
					}
					var staged frictionRecord
					if json.Unmarshal([]byte(strArg(p.Arguments, frictionArg, "")), &staged) != nil || staged.SourceID != r.SourceID {
						continue
					}
					if p.Arguments[frictionArg] != args[i][frictionArg] {
						return fmt.Errorf("Drona source %s conflicts with its pending proposal", r.SourceID)
					}
					result["status"], result["proposal_id"] = "pending", p.ID
					break
				}
			}
			results = append(results, result)
		}
		for i, result := range results {
			if result["status"] != nil {
				continue
			}
			staged, err := stageMCPWriteProposalHeld(cfg, args[i], records[i].Author, []string{"review Drona import"})
			if err != nil {
				return fmt.Errorf("stage Drona source %s; rerun import to reconcile pending records: %w", records[i].SourceID, err)
			}
			result["status"], result["proposal_id"] = "pending", proposalIDOf(staged)
		}
		return nil
	})
	return map[string]any{"scope": packet.Scope, "records": results}, err
}
