package mora

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/pyranthus-hq/mora/internal/atomicio"
	indexstore "github.com/pyranthus-hq/mora/internal/index"
	"github.com/pyranthus-hq/mora/internal/leasefile"
	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// frictionUnscoped holds Drona reports that name no project.
const frictionUnscoped = "project:drona-unscoped"

const frictionStoreMaxBytes = 256 << 10

// inSearchIndex is the one place that decides whether a memory has rows in the
// search index. A tombstone never has. Imported friction history has, unless
// config.toml says friction_history_search = "off"; then only friction recall
// and a read by ID find it. A change needs `mora index rebuild`.
func inSearchIndex(cfg Config, m Memory) bool {
	if m.DeletedAt != "" {
		return false
	}
	return cfg.FrictionHistorySearch != "off" || !isFrictionHistory(m)
}

func isFrictionHistory(m Memory) bool {
	if m.Meta[frictionArg] == nil {
		return false
	}
	r, err := frictionFromMemory(m)
	return err == nil && r.SourceID != ""
}

// frictionRun is the receipt of one import. It lives in the state directory and
// only the import writes it. Its hashes are what tells an imported record from
// a note that copies its tags, text or ID form: no write command and no MCP tool
// can put an entry here.
type frictionRun struct {
	Version     int                 `json:"version"`
	ID          string              `json:"id"`
	Seq         int                 `json:"seq"` // one more than any earlier run
	StartedAt   string              `json:"started_at"`
	Records     []frictionRunRecord `json:"records"`
	CreatedDirs []string            `json:"created_dirs,omitempty"` // relative to the vault
}

type frictionRunRecord struct {
	MemoryID string `json:"memory_id"`
	SourceID string `json:"source_id"`
	Scope    string `json:"scope"`
	SHA256   string `json:"sha256"`
}

var frictionRunID = regexp.MustCompile(`^frun_[A-Za-z0-9_]{1,64}$`)

func frictionRunDir(cfg Config) string { return filepath.Join(cfg.StateDir, "friction-imports") }

func readFrictionRun(cfg Config, id string) (frictionRun, error) {
	var run frictionRun
	if !frictionRunID.MatchString(id) {
		return run, errors.New("invalid friction import run ID")
	}
	raw, err := os.ReadFile(filepath.Join(frictionRunDir(cfg), id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return run, fmt.Errorf("no friction import run %s", id)
	}
	if err != nil {
		return run, err
	}
	if err := json.Unmarshal(raw, &run); err != nil || run.Version != 1 || run.ID != id {
		return run, fmt.Errorf("friction import run %s is damaged", id)
	}
	return run, nil
}

func listFrictionRuns(cfg Config) ([]frictionRun, error) {
	entries, err := os.ReadDir(frictionRunDir(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []frictionRun
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !e.Type().IsRegular() {
			continue
		}
		run, err := readFrictionRun(cfg, id)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, nil
}

// importedFrictionPaths returns the files that are still, byte for byte, what an
// import wrote. The review list leaves these out and counts them. A record that
// was edited or confirmed since is not among them.
func importedFrictionPaths(cfg Config) (map[string]bool, error) {
	runs, err := listFrictionRuns(cfg)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, run := range runs {
		for _, r := range run.Records {
			path, err := memoryPath(cfg, Memory{Scope: r.Scope, ID: r.MemoryID})
			if err != nil {
				return nil, err
			}
			if raw, err := os.ReadFile(path); err == nil && indexstore.ContentSHA256(raw) == r.SHA256 {
				paths[cleanVaultPath(path)] = true
			}
		}
	}
	return paths, nil
}

// indexedImportedFriction counts the tentative index rows of the records that
// importedFrictionPaths leaves out of the review list, so the notice and the
// list agree.
func indexedImportedFriction(ctx context.Context, cfg Config, db *sql.DB) (int, error) {
	paths, err := importedFrictionPaths(cfg)
	if err != nil || len(paths) == 0 {
		return 0, err
	}
	rows, err := db.QueryContext(ctx, `SELECT path FROM memories WHERE id LIKE 'mem_friction_%' AND instr(','||tags||',', ?) > 0`, ","+memory.TentativeTag+",")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return 0, err
		}
		if paths[cleanVaultPath(path)] {
			n++
		}
	}
	return n, rows.Err()
}

func importedFrictionLine(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Not listed: %d imported history notes, not reviewed. \"mora friction undo\" lists their imports.\n", n)
}

func isExistingDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

type dronaReport struct {
	ID         string   `json:"feedback_id"`
	Kind       string   `json:"kind"`
	Summary    string   `json:"summary"`
	Expected   string   `json:"expected"`
	Reporter   string   `json:"reporter"`
	ObservedAt string   `json:"observed_at"`
	SourceRefs []string `json:"source_refs"`
	Context    struct {
		Scope       string `json:"scope"`
		Task        string `json:"task"`
		Environment string `json:"environment"`
	} `json:"context"`
}

type dronaRecovery struct {
	ID          string `json:"id"`
	FeedbackID  string `json:"feedback_id"`
	Scope       string `json:"scope"`
	Outcome     string `json:"outcome"`
	Summary     string `json:"summary"`
	AppliesWhen string `json:"applies_when"`
	Environment string `json:"environment"`
	Reporter    string `json:"reporter"`
	RecordedAt  string `json:"recorded_at"`
	Evidence    []struct {
		Ref string `json:"ref"`
	} `json:"evidence"`
}

// dronaFeedbackCategory maps the kinds Drona stores to categories.
var dronaFeedbackCategory = map[string]string{
	"tool-fault": "tool", "retrieval-miss": "retrieval", "missing-memory": "memory", "correction": "memory",
	"duplicate": "memory", "docs-gap": "docs", "config-default": "config", "workflow-rule": "workflow", "workflow": "workflow",
}

// dronaDigest is the hash Drona names a record by: SHA-256 of the JSON that
// Python's json.dumps writes with sorted keys, no spaces and ASCII only.
func dronaDigest(fields map[string]any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return "", err
	}
	var out strings.Builder
	for _, r := range strings.TrimSuffix(b.String(), "\n") {
		switch {
		case r < 0x7f:
			out.WriteRune(r)
		case r > 0xffff:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&out, `\u%04x`, r)
		}
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(out.String()))), nil
}

// readDronaFile decodes one store file twice: typed for use, and as plain
// fields for the check of its ID.
func readDronaFile(path string, target any) (map[string]any, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > frictionStoreMaxBytes {
		return nil, errors.New("not a regular file of a normal size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, target); err != nil {
		return nil, err
	}
	var fields map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return fields, d.Decode(&fields)
}

func dronaReportIDOK(id string, fields map[string]any) bool {
	identity := map[string]any{}
	for _, k := range []string{"kind", "subject", "summary", "expected", "source_refs", "trust"} {
		identity[k] = fields[k]
	}
	for _, k := range []string{"tool", "error_class", "resource"} {
		if s, _ := fields[k].(string); s != "" {
			identity[k] = s
		}
	}
	if c, _ := fields["context"].(map[string]any); len(c) > 0 {
		identity["context"] = c
	}
	sum, err := dronaDigest(identity)
	return err == nil && id == "feedback-"+sum[:16]
}

func dronaRecoveryIDOK(id string, fields map[string]any) bool {
	delete(fields, "id")
	delete(fields, "recorded_at")
	sum, err := dronaDigest(fields)
	return err == nil && id == "recovery-"+sum[:24]
}

type frictionRefusal struct {
	SourceID string `json:"source_id"`
	Kind     string `json:"kind"`
	Reason   string `json:"reason"`
}

// frictionImportResult reports counts. It never repeats refused text.
type frictionImportResult struct {
	RunID           string            `json:"run_id,omitempty"`
	Reports         int               `json:"reports"`
	Recoveries      int               `json:"recoveries"`
	Added           int               `json:"added"`
	AlreadySaved    int               `json:"already_saved"`
	OtherProjects   int               `json:"other_projects"`
	EvidenceOmitted int               `json:"records_with_evidence_left_out"`
	Refused         []frictionRefusal `json:"refused"`
	RefusedReasons  map[string]int    `json:"refused_reasons"`
	Warning         string            `json:"warning,omitempty"`
}

// historyMemory shapes one history record as Mora will save it, with the
// evidence references that pass the safety checks. A reason means refused.
func historyMemory(scope string, r frictionRecord, refs []string) (Memory, string) {
	r.Evidence = "drona:" + r.SourceID
	check := func(r frictionRecord) (Memory, string) {
		m, err := r.memory(scope)
		if err != nil {
			return m, err.Error()
		}
		return m, strings.Join(tentativeHoldReasons(m), ", ")
	}
	m, reason := check(r)
	if reason != "" {
		return m, reason
	}
	for _, ref := range refs {
		next := r
		next.MoreEvidence = append(slices.Clone(r.MoreEvidence), ref)
		if _, reason := check(next); reason != "" {
			r.EvidenceOmitted++
		} else {
			r = next
		}
	}
	return check(r)
}

// importDronaStore copies the reports and fixes of a Drona store into the vault
// as agent-written history. Each saves the way an agent's tentative write does,
// always tentative and always type fact. One that a safety check stops is
// refused and counted; nothing goes to the approval queue.
func importDronaStore(ctx context.Context, cfg Config, f frictionFlags) (*frictionImportResult, error) {
	if len(f.args) != 0 {
		return nil, errors.New(frictionUsage)
	}
	switch policy := configMCPWritePolicy(cfg); policy {
	case mcpWritePolicyOpen, mcppkg.WritePolicyTentative:
	default:
		return nil, fmt.Errorf("friction history import refused: mcp_write_policy=%s does not let agents save without approval", policy)
	}
	// A bound folder takes its own project and the tooling. An unbound folder
	// takes the whole store, unless --scope names a project.
	only, err := frictionReach(cfg, f.scope)
	if err != nil {
		return nil, err
	}
	var result *frictionImportResult
	err = withFrictionImportGuard(cfg, func() error {
		var planned []Memory
		result, planned, err = planDronaImport(cfg, f.drona, only)
		if err != nil || len(planned) == 0 {
			return err
		}
		return writeDronaImport(ctx, cfg, result, planned)
	})
	return result, err
}

// withFrictionImportGuard lets one import or undo run at a time.
func withFrictionImportGuard(cfg Config, fn func() error) error {
	return leasefile.WithGuard(filepath.Join(cfg.StateDir, "friction-import"), fn)
}

func planDronaImport(cfg Config, dir string, only []string) (*frictionImportResult, []Memory, error) {
	if inner := filepath.Join(dir, "improve"); isExistingDir(inner) {
		dir = inner
	}
	if !isExistingDir(filepath.Join(dir, "feedback")) {
		return nil, nil, fmt.Errorf("%s is not a Drona store: it has no feedback folder", dir)
	}
	// list returns the JSON files of one store folder whose names start with prefix.
	list := func(prefix string, parts ...string) ([]string, error) {
		folder := filepath.Join(append([]string{dir}, parts...)...)
		entries, err := os.ReadDir(folder)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		var paths []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), prefix) && strings.HasSuffix(e.Name(), ".json") {
				paths = append(paths, filepath.Join(folder, e.Name()))
			}
		}
		return paths, err
	}
	res := &frictionImportResult{Refused: []frictionRefusal{}, RefusedReasons: map[string]int{}}
	refuse := func(kind, id, reason string) {
		res.Refused = append(res.Refused, frictionRefusal{id, kind, reason})
		res.RefusedReasons[kind+": "+reason]++
	}
	// Drona keeps a scope that somebody assigned later in a file of its own, with
	// a checksum. An empty value marks a file that fails the check.
	assigned := map[string]string{}
	paths, err := list("feedback-", "context", "scopes")
	if err != nil {
		return nil, nil, err
	}
	for _, path := range paths {
		var v struct {
			ID    string `json:"feedback_id"`
			Scope string `json:"scope"`
			Sum   string `json:"sha256"`
		}
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		assigned[id] = ""
		fields, err := readDronaFile(path, &v)
		if err != nil || v.ID != id {
			continue
		}
		sum, err := dronaDigest(map[string]any{"feedback_id": v.ID, "scope": v.Scope, "source": fields["source"]})
		if err == nil && sum == v.Sum {
			assigned[id] = v.Scope
		}
	}
	var planned []Memory
	// plan keeps a record that is new, and refuses one that differs from the
	// record already saved under its ID.
	plan := func(scope string, r frictionRecord, refs []string) (bool, error) {
		m, reason := historyMemory(scope, r, refs)
		if reason != "" {
			refuse(r.Kind, r.SourceID, reason)
			return false, nil
		}
		m.ID = frictionID(scope, r.Kind, r.SourceID)
		saved, found, err := frictionAt(cfg, scope, m.ID)
		if err != nil {
			return false, err
		}
		if found {
			if saved.Meta[frictionArg] != m.Meta[frictionArg] {
				refuse(r.Kind, r.SourceID, "differs from the record saved under its ID")
				return true, nil
			}
			res.AlreadySaved++
			return true, nil
		}
		if meta, _ := frictionFromMemory(m); meta.EvidenceOmitted > 0 {
			res.EvidenceOmitted++
		}
		planned = append(planned, m)
		return true, nil
	}
	const (
		reportSaved = iota + 1
		reportRefused
		reportElsewhere
	)
	state, scopes := map[string]int{}, map[string]string{}
	if paths, err = list("feedback-", "feedback"); err != nil {
		return nil, nil, err
	}
	for _, path := range paths {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		res.Reports++
		var d dronaReport
		fields, err := readDronaFile(path, &d)
		if err != nil || d.ID != id || !frictionFeedbackID.MatchString(id) || !dronaReportIDOK(id, fields) {
			state[id] = reportRefused
			refuse("report", id, "unreadable, or its content does not match its ID")
			continue
		}
		scope := d.Context.Scope
		if later, ok := assigned[id]; ok {
			if later == "" || (scope != "" && scope != later) {
				state[id] = reportRefused
				refuse("report", id, "its assigned scope is damaged or conflicts with its own")
				continue
			}
			scope = later
		}
		if scope == "" {
			scope = frictionUnscoped
		}
		scopes[id] = scope
		if len(only) > 0 && !slices.Contains(only, scope) {
			state[id] = reportElsewhere
			res.OtherProjects++
			continue
		}
		if !validFrictionScope(scope) {
			state[id] = reportRefused
			refuse("report", id, "scope is not a project")
			continue
		}
		ok, err := plan(scope, frictionRecord{Kind: "report", SourceID: id, Author: d.Reporter, Source: "drona", At: d.ObservedAt,
			Symptom: d.Summary, Expected: d.Expected, Category: dronaFeedbackCategory[d.Kind],
			Task: d.Context.Task, Environment: d.Context.Environment}, d.SourceRefs)
		if err != nil {
			return nil, nil, err
		}
		state[id] = reportRefused
		if ok {
			state[id] = reportSaved
		}
	}
	if paths, err = list("recovery-", "context", "recoveries"); err != nil {
		return nil, nil, err
	}
	for _, path := range paths {
		id := strings.TrimSuffix(filepath.Base(path), ".json")
		res.Recoveries++
		var d dronaRecovery
		fields, err := readDronaFile(path, &d)
		if err != nil || d.ID != id || !frictionRecoveryID.MatchString(id) || !dronaRecoveryIDOK(id, fields) {
			refuse("recovery", id, "unreadable, or its content does not match its ID")
			continue
		}
		scope := scopes[d.FeedbackID]
		switch {
		case state[d.FeedbackID] == reportElsewhere:
			res.OtherProjects++
			continue
		case state[d.FeedbackID] == reportRefused:
			refuse("recovery", id, "its report was refused")
			continue
		case state[d.FeedbackID] != reportSaved || d.Scope != scope:
			refuse("recovery", id, "its report is missing or in another scope")
			continue
		}
		var refs []string
		for _, e := range d.Evidence {
			refs = append(refs, e.Ref)
		}
		if _, err := plan(scope, frictionRecord{Kind: "recovery", SourceID: id, ReportID: frictionID(scope, "report", d.FeedbackID),
			Author: d.Reporter, Source: "drona", At: d.RecordedAt, Summary: d.Summary, Outcome: d.Outcome,
			AppliesWhen: d.AppliesWhen, Environment: d.Environment}, refs); err != nil {
			return nil, nil, err
		}
	}
	return res, planned, nil
}

// writeDronaImport saves the planned records. The run receipt with every ID and
// hash is durable first, so an import that stops half way can still be undone,
// and a second import adds the rest under a run of its own.
func writeDronaImport(ctx context.Context, cfg Config, res *frictionImportResult, planned []Memory) error {
	now := time.Now().UTC()
	runs, err := listFrictionRuns(cfg)
	if err != nil {
		return err
	}
	run := frictionRun{Version: 1, ID: "frun_" + newID(), Seq: 1, StartedAt: now.Format(time.RFC3339)}
	for _, old := range runs {
		run.Seq = max(run.Seq, old.Seq+1)
	}
	for _, m := range planned {
		saved := m
		saved.Tags = []string{memory.TentativeTag}
		body, err := renderMemory(saved)
		if err != nil {
			return err
		}
		run.Records = append(run.Records, frictionRunRecord{MemoryID: m.ID, SourceID: mustFriction(m).SourceID, Scope: m.Scope, SHA256: indexstore.ContentSHA256(body)})
		path, err := memoryPath(cfg, m)
		if err != nil {
			return err
		}
		// Note each folder this import will create, deepest first, for the undo.
		for dir := filepath.Dir(path); dir != cfg.VaultDir && !isExistingDir(dir); dir = filepath.Dir(dir) {
			rel, err := filepath.Rel(cfg.VaultDir, dir)
			if err != nil || !filepath.IsLocal(rel) {
				return fmt.Errorf("record %s would be saved outside the vault", m.ID)
			}
			if !slices.Contains(run.CreatedDirs, rel) {
				run.CreatedDirs = append(run.CreatedDirs, rel)
			}
		}
	}
	slices.SortFunc(run.CreatedDirs, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	body, err := json.MarshalIndent(run, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(frictionRunDir(cfg), 0o700); err != nil {
		return err
	}
	if err := atomicio.WriteDurable(filepath.Join(frictionRunDir(cfg), run.ID+".json"), append(body, '\n'), 0o600); err != nil {
		return err
	}
	res.RunID = run.ID
	defer scheduleAuthoredReconciliation(cfg)
	indexing := true
	for _, m := range planned {
		id := m.ID
		m, op, err := createMemory(ctx, cfg, m, withExplicitMemoryID(id), withTentative())
		if errors.Is(err, errMemoryAlreadyExists) {
			res.AlreadySaved++
			continue
		}
		if err != nil {
			return fmt.Errorf("import stopped after %d records of run %s; run the import again to add the rest: %w", res.Added, run.ID, err)
		}
		res.Added++
		if err := appendAgentWriteLog(cfg, time.Now(), "write", m, "friction-import/"+run.ID); err != nil {
			res.Warning = fmt.Sprintf("the records are saved, but %s could not be appended: %v", agentWriteLogName, err)
		}
		if !indexing {
			continue
		}
		if err := indexUpsert(ctx, cfg, m); err != nil {
			indexing = false // the markers stay; the rebuild below covers the rest
			res.Warning = fmt.Sprintf("the records are saved, but the search index is behind: %v; run `mora index rebuild`", err)
			continue
		}
		if authoredWriteProjectionPending(cfg, op) {
			_ = markFTSCommitted(cfg, op) // on failure the marker keeps its dirty form, the safe direction
		}
	}
	return nil
}

func mustFriction(m Memory) frictionRecord {
	r, _ := frictionFromMemory(m)
	return r
}

type frictionUndoRecord struct {
	MemoryID string `json:"memory_id"`
	SourceID string `json:"source_id"`
	Status   string `json:"status"`
}

type frictionUndoResult struct {
	RunID   string               `json:"run_id,omitempty"`
	Applied bool                 `json:"applied"`
	Counts  map[string]int       `json:"counts,omitempty"`
	Records []frictionUndoRecord `json:"records,omitempty"`
	Runs    []map[string]any     `json:"runs,omitempty"`
}

// undoFrictionRun removes exactly the records one import wrote. Without --apply
// it only lists them. A record whose file changed since, by an edit or by a
// confirm, stays and is reported. So does one that a newer import lists: that
// import wrote the file that is there now.
func undoFrictionRun(ctx context.Context, cfg Config, f frictionFlags, stderr io.Writer) (*frictionUndoResult, error) {
	if len(f.args) > 1 || f.scope != "" || (len(f.args) == 0 && f.apply) {
		return nil, errors.New(frictionUsage)
	}
	// A bound folder sees and undoes only the imports of its project and the tooling.
	only, err := frictionReach(cfg, "")
	if err != nil {
		return nil, err
	}
	inReach := func(run frictionRun) bool {
		return only == nil || !slices.ContainsFunc(run.Records, func(r frictionRunRecord) bool { return !slices.Contains(only, r.Scope) })
	}
	if len(f.args) == 0 {
		runs, err := listFrictionRuns(cfg)
		res := &frictionUndoResult{Runs: []map[string]any{}}
		for _, run := range runs {
			if inReach(run) {
				res.Runs = append(res.Runs, map[string]any{"run_id": run.ID, "started_at": run.StartedAt, "records": len(run.Records)})
			}
		}
		return res, err
	}
	run, err := readFrictionRun(cfg, f.args[0])
	if err != nil {
		return nil, err
	}
	if !inReach(run) {
		return nil, fmt.Errorf("friction undo refused: run %s has records of another project; run it from a folder that is not bound to a project", run.ID)
	}
	if !f.apply {
		return undoFrictionRecords(ctx, cfg, run, false, stderr)
	}
	switch policy := configMCPWritePolicy(cfg); policy {
	case mcpWritePolicyOpen, mcppkg.WritePolicyTentative:
	default:
		return nil, fmt.Errorf("friction undo refused: mcp_write_policy=%s", policy)
	}
	var res *frictionUndoResult
	err = withFrictionImportGuard(cfg, func() (err error) {
		res, err = undoFrictionRecords(ctx, cfg, run, true, stderr)
		return err
	})
	return res, err
}

func undoFrictionRecords(ctx context.Context, cfg Config, run frictionRun, apply bool, stderr io.Writer) (*frictionUndoResult, error) {
	runs, err := listFrictionRuns(cfg)
	if err != nil {
		return nil, err
	}
	newer := map[frictionRunRecord]bool{}
	var created []string // by any import: undoing two of them in any order leaves no folder
	for _, other := range runs {
		created = append(created, other.CreatedDirs...)
		if other.Seq > run.Seq {
			for _, r := range other.Records {
				newer[frictionRunRecord{MemoryID: r.MemoryID, Scope: r.Scope}] = true
			}
		}
	}
	res := &frictionUndoResult{RunID: run.ID, Applied: apply, Counts: map[string]int{}, Records: []frictionUndoRecord{}}
	reconcile := false
	emptied := map[string]bool{} // folders that lost a record now, and their parents
	for _, r := range run.Records {
		status, again := "in_newer_run", false
		if !newer[frictionRunRecord{MemoryID: r.MemoryID, Scope: r.Scope}] {
			if status, again, err = undoFrictionRecord(ctx, cfg, r, apply, stderr); err != nil {
				return nil, fmt.Errorf("undo of run %s stopped at %s after removing %d records; run it again: %w", run.ID, r.MemoryID, res.Counts["removed"], err)
			}
		}
		if status == "removed" {
			path, err := memoryPath(cfg, Memory{Scope: r.Scope, ID: r.MemoryID})
			if err != nil {
				return nil, err
			}
			for dir := filepath.Dir(path); dir != cfg.VaultDir && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
				emptied[dir] = true
			}
		}
		reconcile = reconcile || again
		res.Counts[status]++
		res.Records = append(res.Records, frictionUndoRecord{r.MemoryID, r.SourceID, status})
	}
	slices.SortFunc(created, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, rel := range created {
		dir := filepath.Join(cfg.VaultDir, rel)
		if !filepath.IsLocal(rel) || !emptied[dir] {
			continue
		}
		if st, err := os.Lstat(dir); err == nil && st.IsDir() {
			_ = os.Remove(dir) // fails, as it must, when the folder is not empty
		}
	}
	if reconcile {
		if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
			fmt.Fprintf(stderr, "warning: the records are removed, but the index rebuild is pending: %v\n", err)
		}
	}
	return res, nil
}

func undoFrictionRecord(ctx context.Context, cfg Config, r frictionRunRecord, apply bool, stderr io.Writer) (status string, reconcile bool, err error) {
	path, err := memoryPath(cfg, Memory{Scope: r.Scope, ID: r.MemoryID})
	if err != nil {
		return "", false, err
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "already_gone", false, nil
	}
	if err != nil {
		return "", false, err
	}
	m, perr := parseVaultMemoryBytes(cfg, path, raw)
	if indexstore.ContentSHA256(raw) != r.SHA256 {
		if perr == nil && !memory.IsTentative(m) {
			return "kept_confirmed", false, nil
		}
		return "kept_changed", false, nil
	}
	if perr != nil {
		return "", false, perr
	}
	if !apply {
		return "would_remove", false, nil
	}
	m.Path = path
	_, _, reconcile, err = undoMemory(ctx, cfg, m, true, r.SHA256, stderr)
	return "removed", reconcile, err
}
