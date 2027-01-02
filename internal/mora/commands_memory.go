package mora

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/pyranthus-hq/mora/internal/activity"
	"github.com/pyranthus-hq/mora/internal/disposition"
	"github.com/pyranthus-hq/mora/internal/genericutil"
	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memory"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

// cmdWrite saves an agent-written note. With --mine it saves the note
// owner-confirmed instead, but only in the owner's own terminal and only after
// the owner reads the note and types yes.
func cmdWrite(ctx context.Context, args []string, stdout, stderr io.Writer, stdin io.Reader) error {
	fs := flag.NewFlagSet("write", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "global", "scope (default: the project this folder is bound to, else global)")
	mtype := fs.String("type", "insight", "memory type")
	title := fs.String("title", "", "title")
	text := fs.String("text", "", "text")
	tags := fs.String("tags", "", "comma-separated tags")
	source := fs.String("source", "manual", "source")
	target := fs.String("target", "", "target memory id")
	dispositionValue := fs.String("disposition", "", "not-context|keep|done|outdated")
	asOf := fs.String("as-of", "", "decision validity instant (RFC3339)")
	durability := fs.String("durability", "", "decision durability: provisional|working|standing")
	flip := fs.String("flip-conditions", "", "semicolon-separated conditions that reverse a decision")
	reviewBy := fs.String("review-by", "", "optional decision review deadline (RFC3339)")
	mine := fs.Bool("mine", false, "save as your own statement (owner-confirmed); needs your own terminal and a typed yes")
	jsonOut := fs.Bool("json", false, "json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *mine {
		if err := requireVerifiedOwnerAction(ownerAction{Kind: "memory.write"}); err != nil {
			return err
		}
		if err := requireMineTerminal(stdin, "write"); err != nil {
			return err
		}
	}
	if *text == "" && fs.NArg() > 0 {
		*text = strings.Join(fs.Args(), " ")
	}
	if *title == "" || *text == "" {
		return errors.New("--title and --text are required")
	}
	if err := disposition.ValidateFields(*target, *dispositionValue); err != nil {
		return newMoraError(errCodeUsageUnknownValue, "usage", err, "%v", err)
	}
	_, targetSupplied := false, false
	_, dispositionSupplied := false, false
	_, typeSupplied := false, false
	scopeSupplied := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "scope" {
			scopeSupplied = true
		}
		if f.Name == "target" {
			targetSupplied = true
		}
		if f.Name == "disposition" {
			dispositionSupplied = true
		}
		if f.Name == "type" {
			typeSupplied = true
		}
	})
	if (targetSupplied && *target == "") || (dispositionSupplied && *dispositionValue == "") {
		return newMoraError(errCodeUsageUnknownValue, "usage", nil, "--target and --disposition cannot be empty when supplied")
	}
	if *target != "" || *dispositionValue != "" {
		if (typeSupplied && *mtype != "correction") || (!typeSupplied && *mtype != "insight") {
			return newMoraError(errCodeUsageUnknownValue, "usage", nil, "--target/--disposition require --type correction")
		}
		*mtype = "correction"
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if *scope == "" {
		*scope = "global"
	}
	if !scopeSupplied && *target == "" {
		// Standing in a folder bound to a project, a note belongs to that project
		// unless the person says otherwise. Anything unreadable keeps global.
		if wd, werr := os.Getwd(); werr == nil {
			if bound, _, found, lerr := lookupProject(cfg, wd); lerr == nil && found {
				*scope = bound
				fmt.Fprintf(stderr, "saving to %s (this folder is bound to it); pass --scope global to save it for everything\n", clipProjectScope(bound))
			}
		}
	}
	m := Memory{Scope: *scope, Type: *mtype, Title: *title, Tags: genericutil.SplitCSV(*tags), Source: *source, CreatedAt: time.Now().Format(time.RFC3339), Text: *text}
	if *target != "" {
		m.Meta = map[string]any{"target": *target}
		if *dispositionValue != "" {
			m.Meta["disposition"] = *dispositionValue
		}
	}
	if err := validateDispositionPublish(cfg, m); err != nil {
		return err
	}
	if m.Type == "decision" {
		m.Decision = decisionValidityFromFlags(m.CreatedAt, *asOf, *durability, *flip, *reviewBy)
	} else if *asOf != "" || *durability != "" || *flip != "" || *reviewBy != "" {
		return errors.New("decision validity flags require --type decision")
	}
	// Create-exclusive publish: a colliding newID can never clobber an existing
	// memory (os.Link fails EEXIST → re-mint), so a same-instant concurrent writer
	// never silently loses its write. createMemory sets m.ID and m.Path.
	var op pendingOp
	var opts []createOption
	// A plain write follows the configured policy for every caller, in and outside
	// an agent session. Only --mine asks the owner rule, which reads the markers of
	// an agent session.
	tentative := false
	if *mine {
		if !askOwner(stderr, stdin, m, "Save this as your own statement?") {
			return errors.New("Not saved.")
		}
		opts = append(opts, withOwnerConfirmed())
	} else {
		action, actionErr := cliCaptureAction(cfg)
		if actionErr != nil {
			return actionErr
		}
		switch action {
		case mcppkg.ActionRefuse:
			return errors.New("CLI write refused by configured mutation policy")
		case mcppkg.ActionPropose:
			staged, err := stageCLICapture(cfg, m, nil)
			if err != nil {
				return err
			}
			return emitReceipt(stdout, "mora.write", 1, staged)
		case mcppkg.ActionTentative:
			if reasons := tentativeHoldReasons(m); len(reasons) > 0 {
				staged, err := stageCLICapture(cfg, m, reasons)
				if err != nil {
					return err
				}
				return emitReceipt(stdout, "mora.write", 1, staged)
			}
			opts = append(opts, withTentative())
			tentative = true
		}
	}
	m, op, err = createMemory(ctx, cfg, m, opts...)
	if err != nil {
		return err
	}
	if tentative {
		// The same audit line an MCP write leaves, so `mora undo` reaches it.
		if lerr := appendAgentWriteLog(cfg, time.Now(), "write", m, "cli"); lerr != nil {
			fmt.Fprintf(stderr, "warning: memory %s saved, but %s could not be appended: %v\n", m.ID, agentWriteLogName, lerr)
		}
		fmt.Fprintln(stderr, "saved as a tentative capture: it stays out of authoritative recall until the owner confirms it with `mora review` in their own terminal")
	}
	m = decorateDecision(m, time.Now())
	done := func(indexed bool) error {
		if *jsonOut {
			return emitReceipt(stdout, "mora.write", 1, newWriteReceipt(m, indexed, *mine))
		}
		if err := emit(stdout, m, false); err != nil {
			return err
		}
		if !*mine {
			// A person at their own terminal who typed `mora write` meant their
			// own note, but without --mine it is stored as unconfirmed. Say so
			// once, on stderr. Agents, pipes and --json never get the hint.
			if !tentative && rulesInteractive(stdin) {
				fmt.Fprintln(stderr, "note: saved as unconfirmed. Pass --mine to save it as your own statement (it asks you to confirm here).")
			}
			return nil
		}
		_, err := fmt.Fprintln(stdout, "saved as owner-confirmed: agents read it as your own statement")
		return err
	}
	// The vault write already succeeded (vault is truth; the index is a derived
	// cache). Reflect just this one memory into the index (O(1)) instead of a full
	// vault rebuild, so concurrent agent writers don't serialize whole-vault
	// rebuilds. A BLOCKED index update — vault looks empty or unfamiliar — must NOT
	// fail the write: failing here would lose nothing on disk but would report the
	// save as failed, inviting a retry that mints a duplicate memory. Mirror the MCP
	// write_memory degraded-success path: warn loudly, still emit the saved
	// memory, and exit 0. Any OTHER index error is a genuine failure → surface it.
	if err := indexUpsert(ctx, cfg, m); err != nil {
		// The op REMAINS on failure — the vault has the memory, the index does not,
		// so the index reads dirty until a rebuild covers it (A2). Do not retire it.
		if errors.Is(err, errRebuildBlocked) {
			fmt.Fprintf(stderr, "warning: memory saved but the search index was not updated (vault looks empty or unfamiliar); run `mora index rebuild --force` after checking vault_dir\n")
			return done(false)
		}
		return err
	}
	// Keep the marker until the elected full reconciliation has committed: indexUpsert
	// makes FTS immediately visible, but only rebuildIndex can make graph, vectors,
	// and commitments byte-identical to the vault. The FTS-committed form tells
	// health the write is already searchable (refreshing, not dirty). The warning
	// is a diagnostic and rides stderr so it can never share stdout with the --json
	// receipt (CON-02).
	if authoredWriteProjectionPending(cfg, op) {
		if err := markFTSCommitted(cfg, op); err != nil {
			fmt.Fprintf(stderr, "warning: memory saved and searchable, but its index marker could not be updated: %v\n", err)
		}
	}
	if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "warning: memory saved and text search updated, but full index reconciliation is pending: %v\n", err)
	}
	return done(true)
}

type writeReceipt struct {
	ID           string `json:"id"`
	Path         string `json:"path"`
	Scope        string `json:"scope"`
	Type         string `json:"type"`
	Title        string `json:"title"`
	IndexUpdated bool   `json:"index_updated"`
	// OwnerConfirmed is set only when the note was saved owner-confirmed.
	OwnerConfirmed bool `json:"owner_confirmed,omitempty"`
	// Trust is "tentative" when the note was saved as an unreviewed agent note,
	// the same value write_memory reports on memory.trust. Absent otherwise.
	Trust string `json:"trust,omitempty"`
}

func newWriteReceipt(m Memory, indexUpdated, ownerConfirmed bool) writeReceipt {
	return writeReceipt{
		ID:             m.ID,
		Path:           m.Path,
		Scope:          m.Scope,
		Type:           m.Type,
		Title:          m.Title,
		IndexUpdated:   indexUpdated,
		OwnerConfirmed: ownerConfirmed,
		Trust:          m.Trust,
	}
}
func cmdRead(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "json")
	if err := fs.Parse(flagsFirst(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("read requires memory id")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	m, err := findMemory(cfg, fs.Arg(0))
	if err != nil {
		// Read-only fallback: ids from subscribed share corpora are searchable,
		// so they must be readable too. Delete paths never take this fallback.
		if sm, ok := findSharedMemory(cfg, fs.Arg(0)); ok {
			if *jsonOut {
				return emitReceipt(stdout, "mora.read", 1, memory.WithProvenance(sm))
			}
			printHealthBannerLine(stdout, cfg, time.Now())
			return emitMemoryWithBody(stdout, sm)
		}
		return err
	}
	if *jsonOut {
		// The envelope MERGES into the memory object, so every field `read
		// --json` published before stays at its top-level location (CON-05).
		return emitReceipt(stdout, "mora.read", 1, memory.Spoken(memory.WithProvenance(m)))
	}
	printHealthBannerLine(stdout, cfg, time.Now())
	return emitMemoryWithBody(stdout, m)
}

// readBodyRunes bounds the note text `mora read` prints for a person. A note
// can be a whole chat export; --json always carries the full text.
const readBodyRunes = 8000

// emitMemoryWithBody prints the id/scope/title header line, then the note's
// text, so `mora read <id>` shows what the note says and not only that it exists.
func emitMemoryWithBody(w io.Writer, m Memory) error {
	// Titles and bodies of ingested notes are untrusted text: escape control
	// characters so a note cannot write to the terminal or the clipboard.
	sty := newStyler(w, false)
	if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n", sty.dim(m.ID), sty.dim(m.Scope), rulesShow(labelledTitle(m))); err != nil {
		return err
	}
	body := strings.TrimSpace(memory.Spoken(m).Text)
	if body == "" {
		return nil
	}
	if r := []rune(body); len(r) > readBodyRunes {
		body = strings.TrimSpace(string(r[:readBodyRunes])) + "\n... (text cut at " + strconv.Itoa(readBodyRunes) + " characters; `mora read " + m.ID + " --json` has all of it)"
	}
	_, err := fmt.Fprintf(w, "\n%s\n", reviewShowText(body))
	return err
}

// memoriesPayload carries a memory list under a named key. `list --json` and
// `search --json` published a bare top-level array before Plan 01-07; an
// envelope needs an object, so the array moved under `memories` — the same
// move Plan 01-04 made for `entities`, `graph`, and `sources list`.
type memoriesPayload struct {
	Memories []Memory `json:"memories"`
}

// newMemoriesPayload keeps the array `[]` and never `null`, the phase-wide rule
// for every emitted slice.
func newMemoriesPayload(items []Memory) memoriesPayload {
	out := make([]Memory, 0, len(items))
	out = append(out, memory.SpokenAll(items)...)
	return memoriesPayload{Memories: out}
}
func cmdList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	now := briefClock()
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "", "scope")
	limit := fs.Int("limit", 20, "limit")
	source := fs.String("source", "", "provider family or instance")
	includeAuthored := fs.Bool("include-authored-writes", false, "include authored CreatedAt placements in event lists, except tentative notes; imported mirrors may be re-dated by resync")
	eventHours := fs.Int("event-since-hours", 0, "explicit source events within this many hours; orders by event time")
	jsonOut := fs.Bool("json", false, "json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if *includeAuthored && *eventHours == 0 {
		return errors.New("include-authored-writes requires event-since-hours")
	}
	eventWindowRequested := hasIntFlag(args, "--event-since-hours")
	if *eventHours < 0 || *eventHours > 24*366 || (eventWindowRequested && *eventHours == 0) || (*eventHours > 0 && (*limit < 1 || *limit > 1000)) {
		return errors.New("list limit must be 1-1000 and event-since-hours must be 1-8784 when specified")
	}
	filterArgs := map[string]any{}
	if *source != "" {
		filterArgs["source"] = *source
	}
	filter, err := parseSearchFilters(filterArgs, now)
	if err != nil {
		return err
	}
	readLimit := *limit
	if *eventHours > 0 {
		readLimit = 0
	}
	items, err := listMemories(cfg, *scope, readLimit, filter)
	if err != nil {
		return err
	}
	if *eventHours > 0 {
		// Plain list labels tentative notes; an event window hides them, as MCP
		// list_memory does, and before the limit so drafts cannot crowd out
		// confirmed notes.
		items = withoutTentative(items)
		items = recentSourceEvents(items, now, *eventHours, *limit, activity.Options{IncludeAuthoredWrites: *includeAuthored})
	}
	items, err = decorateDispositions(cfg, items, now, filter)
	if err != nil {
		return err
	}
	if *jsonOut {
		items = withProvenance(items)
		if *eventHours > 0 {
			from, to := activityWindowBounds(now, *eventHours)
			return emitReceipt(stdout, "mora.list", 1, struct {
				Memories              []Memory `json:"memories"`
				Source                string   `json:"source"`
				EventSinceHours       int      `json:"event_since_hours"`
				IncludeAuthoredWrites bool     `json:"include_authored_writes,omitempty"`
				Order                 string   `json:"order"`
				WindowFrom            string   `json:"window_from"`
				WindowTo              string   `json:"window_to"`
			}{items, *source, *eventHours, *includeAuthored, "source-event", from, to})
		}
		if *source != "" {
			return emitReceipt(stdout, "mora.list", 1, struct {
				Memories []Memory `json:"memories"`
				Source   string   `json:"source"`
			}{items, *source})
		}
		return emitReceipt(stdout, "mora.list", 1, newMemoriesPayload(items))
	}
	printHealthBannerLine(stdout, cfg, time.Now())
	return emit(stdout, items, false)
}

// hasIntFlag distinguishes an omitted numeric flag from an explicitly supplied
// zero. Event windows have no zero sentinel: absent disables filtering.
func hasIntFlag(args []string, name string) bool {
	for _, arg := range args {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// extractSourceFlag removes --source/--source=value from free-text search args.
func extractSourceFlag(args []string) ([]string, string, error) {
	rest := make([]string, 0, len(args))
	source := ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--source":
			if i+1 >= len(args) {
				return nil, "", errors.New("--source requires value")
			}
			source = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--source="):
			source = strings.TrimPrefix(args[i], "--source=")
		default:
			rest = append(rest, args[i])
		}
	}
	if source == "" && len(rest) != len(args) {
		return nil, "", errors.New("--source requires value")
	}
	return rest, source, nil
}

func cmdSearch(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) >= 1 && genericutil.IsHelpFlag(args[0]) {
		fmt.Fprintln(stdout, "usage: mora search <query> [--scope S] [--source connector[:account]] [--event-since-hours N] [--dispositions exclude:value] [--limit N] [--json]")
		return nil
	}
	args, filterArgs, err := extractActivitySearchFlags(args)
	if err != nil {
		return newMoraError(errCodeUsageUnknownValue, "usage", err, "%v", err)
	}
	scope, limit, jsonOut, queryArgs, err := parseSearchArgs(args)
	if err != nil {
		return err
	}
	if len(queryArgs) < 1 {
		return errors.New("search requires query")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	now := briefClock()
	filter, err := parseSearchFilters(filterArgs, now)
	if err != nil {
		return newMoraError(errCodeUsageUnknownValue, "usage", err, "%v", err)
	}
	res, err := defaultSearchForMCP(ctx, cfg, strings.Join(queryArgs, " "), scope, limit, filter)
	if err != nil {
		return err
	}
	items := res.Results
	if len(items) > 0 {
		items, err = decorateExplicitCorrections(cfg, items, now, filter)
		if err != nil {
			return err
		}
	}
	if jsonOut {
		items = withProvenance(items)
		if filter.Active() {
			if items == nil {
				items = []Memory{}
			}
			receipt := filter.Receipt()
			receipt["memories"] = memory.SpokenAll(items)
			if len(filter.ExcludeDispositions) > 0 {
				receipt["excluded_by_disposition"] = res.ExcludedByDisposition
				receipt["exclusion_count_basis"] = "unexcluded-ranked-page"
			}
			return emitReceipt(stdout, "mora.search", 1, receipt)
		}
		return emitReceipt(stdout, "mora.search", 1, newMemoriesPayload(items))
	}
	printHealthBannerLine(stdout, cfg, now)
	if len(items) == 0 {
		fmt.Fprintf(stderr, "No memories match %q. Search matches whole words only.\n", strings.Join(queryArgs, " "))
	}
	return emit(stdout, items, false)
}
func cmdDelete(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	yes := fs.Bool("yes", false, "yes")
	jsonOut := fs.Bool("json", false, "json")
	if err := fs.Parse(flagsFirst(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("delete requires memory id")
	}
	if !*yes {
		return errors.New("refusing to delete without --yes")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if err := cliDestructiveMutationAllowed(cfg, "delete"); err != nil {
		return err
	}
	m, err := findMemory(cfg, fs.Arg(0))
	if err != nil {
		return err
	}
	if err := refuseConnectorDelete(m); err != nil {
		return err
	}
	reconcile, err := deleteMemoryFile(ctx, cfg, m)
	if err != nil {
		return err
	}
	var rerr error
	if *jsonOut {
		rerr = emitReceipt(stdout, "mora.delete", 1, deleteReceipt{ID: m.ID, Deleted: true})
	} else {
		fmt.Fprintf(stdout, "deleted %s\n", m.ID)
	}
	// The receipt is out; now let the graph, vector and commitment projections
	// catch up. Only a long-lived MCP server or an installed index-hourly job
	// would otherwise retire the markers, and a CLI process cannot rely on
	// either. A failure is a warning: the id is already out of the index and
	// suppressed on every read path.
	if reconcile {
		if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
			fmt.Fprintf(stderr, "warning: memory deleted and removed from search, but full index reconciliation is pending: %v\n", err)
		}
	}
	return rerr
}

// refuseConnectorDelete keeps connector evidence intact and points to lasting suppression.
func refuseConnectorDelete(m Memory) error {
	if m.Provider != "" {
		return fmt.Errorf("memory %s came from a connector; a later sync can restore it. Use mora forget --chat %s --yes", m.ID, m.ID)
	}
	return nil
}

// deleteMemoryFile removes one memory from the vault and the index. It is the
// shared core of `mora delete` and `mora undo`; reconcile reports whether the
// caller should run reconcileAuthoredWrites after emitting its receipt.
func deleteMemoryFile(ctx context.Context, cfg Config, m Memory) (reconcile bool, err error) {
	err = withMemoryMutationGuard(cfg, m.ID, func() error {
		var deleteErr error
		reconcile, deleteErr = deleteMemoryFileLocked(ctx, cfg, m)
		return deleteErr
	})
	return reconcile, err
}

// deleteMemoryFileLocked runs while withMemoryMutationGuard holds the memory's
// lock. undoMemory shares this primitive so it does not recursively lock itself.
func deleteMemoryFileLocked(ctx context.Context, cfg Config, m Memory) (reconcile bool, err error) {
	// Mark the delete BEFORE removing the file (A5 row 4): a rebuild that fails
	// after the file is gone would otherwise keep SERVING the deleted content
	// (Finding 4 — a data-safety P0). While the op is pending its memory_id is
	// suppressed on every read path (B4), so fail-closed here is an actual
	// guarantee, not just a banner.
	op, merr := markIndexDirty(ctx, cfg, deleteOp(m))
	if merr != nil {
		return false, merr
	}
	if err := os.Remove(m.Path); err != nil {
		_ = unmarkIndexDirty(cfg, op.OpID) // the file never went away
		return false, err
	}
	markDeleteUnlinked(cfg, op)
	cleanupErr := reconcileProjectRuleScope(cfg, m.Scope)
	if cleanupErr != nil {
		cleanupErr = fmt.Errorf("memory %s deleted, but project rule reconciliation failed: %w", m.ID, cleanupErr)
	}
	reconcile, err = reflectDeleteInIndex(ctx, cfg, m.ID)
	if err != nil {
		// The op REMAINS -> the index reads dirty AND B4 suppresses the deleted id.
		// A partial delete stays a LOUD error with no receipt, mirroring the MCP
		// delete_memory asymmetry: serving deleted content warrants the error,
		// and the retry is harmless. Do not soften this into a receipt.
		return false, errors.Join(fmt.Errorf("memory %s deleted, but the search index could not be updated: %w — run `mora index rebuild`", m.ID, err), cleanupErr)
	}
	return reconcile, cleanupErr
}

type deleteReceipt struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

func cmdContext(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("context", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scope := fs.String("scope", "", "scope")
	query := fs.String("query", "", "query")
	budget := fs.Int("budget", 0, "token budget (default: profile default)")
	jsonOut := fs.Bool("json", false, "json")
	// flag stops at the first bare word, so collect words and keep parsing:
	// `mora context lunch --scope x` must match `mora search lunch` (AUD2).
	var words []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		if n := len(rest) - fs.NArg(); n > 0 && rest[n-1] == "--" {
			words = append(words, fs.Args()...) // after "--" every word is literal
			break
		}
		words = append(words, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(words) > 0 {
		if *query != "" {
			return errors.New("context takes the query once: as words or as --query, not both")
		}
		*query = strings.Join(words, " ")
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	tokenBudget, charBudget := resolveContextBudgetTokens(cfg, *budget)
	var items []Memory
	// The query path reads subscribed shares like search and think do. Without
	// a query there is nothing to rank a shared corpus against, so the output
	// points at the shares instead (nil, and absent, with none).
	var shared *sharedCorporaPointer
	if *query != "" {
		items, err = contextSearchWithShares(ctx, cfg, *query, *scope, 10, searchFilters{})
	} else {
		items, err = listMemories(cfg, *scope, 10)
		shared = sharedCorporaPointerFor(cfg)
	}
	if err != nil {
		return err
	}
	if len(items) > 0 {
		items, err = decorateExplicitCorrections(cfg, items, briefClock(), searchFilters{})
		if err != nil {
			return err
		}
	}
	if *jsonOut {
		// Receipts are budgeted FIRST and the blob gets the remainder (#200).
		// The old order let the blob spend the whole budget, so items[] came
		// back empty on every vault big enough to fill it — and the receipts'
		// own JSON pushed `used` past `budget`. Reserving them up front keeps
		// the structured lane populated and used ≤ budget by construction.
		receipts := contextReceipts(items, charBudget)
		text := buildContext(cfg, items, charBudget-jsonLen(receipts), *query != "")
		used := estimateTokensUsed(len(text) + jsonLen(receipts))
		// Issue #69 was VERIFIED CLOSED (fixed by 469efcd, 2026-07-10): --budget
		// is a TOKEN budget resolved through resolveContextBudgetTokens, items is
		// bounded by contextReceipts, and budget_unit is therefore truthful. Plan
		// 01-07 adds the envelope ONLY — no budget semantics were touched.
		payload := map[string]any{
			"context":     text,
			"items":       receipts,
			"budget_unit": budgetUnitTokens,
			"budget":      tokenBudget,
			"used":        used,
		}
		if shared != nil {
			payload["shared_corpora"] = shared
		}
		return emitReceipt(stdout, "mora.context", 1, payload)
	}
	printHealthBannerLine(stdout, cfg, time.Now())
	fmt.Fprint(stdout, buildContext(cfg, items, charBudget, *query != ""))
	printSharedCorporaPointer(stdout, shared, "this context")
	return nil
}

// cmdThink implements `mora think "<query>" [--scope s] [--limit n] [--json]`:
// the I3 synthesis envelope (hybrid evidence + deterministic gap analysis + a
// synthesis prompt the calling agent's model runs). The deterministic floor is
// fully useful with no model attached.
func cmdThink(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	jsonOut := false
	scope := ""
	limit := 8
	var positional []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			jsonOut = true
		case "--scope":
			if i+1 < len(args) {
				i++
				scope = args[i]
			}
		case "--limit":
			if i+1 < len(args) {
				i++
				if n, perr := strconv.Atoi(args[i]); perr == nil && n > 0 {
					limit = n
				}
			}
		default:
			positional = append(positional, args[i])
		}
	}
	query := strings.TrimSpace(strings.Join(positional, " "))
	if query == "" {
		return errors.New(`usage: mora think "<question>" [--scope s] [--limit n] [--json]`)
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	res, err := buildThink(ctx, cfg, query, scope, limit, time.Now())
	if err != nil {
		return err
	}
	logUsage(cfg, usageEvent{Tool: "think", Query: query, Scope: scope, Results: len(res.Evidence)})
	if jsonOut {
		return emitReceipt(stdout, "mora.think", 1, res)
	}
	printHealthBannerLine(stdout, cfg, time.Now())
	printThink(stdout, res)
	return nil
}
func printThink(w io.Writer, res ThinkResult) {
	fmt.Fprintf(w, "Q: %s\n\nEvidence (%d):\n", res.Query, len(res.Evidence))
	for _, e := range res.Evidence {
		title := e.Title
		if e.Owner != "" {
			title = "[" + e.Owner + "] " + title
		}
		fmt.Fprintf(w, "  [%s] %s — %s\n", e.StableID, title, e.Snippet)
	}
	if res.Gaps.Empty() {
		fmt.Fprintln(w, "\nGaps: none detected.")
	} else {
		fmt.Fprintln(w, "\nWhat the vault does NOT know:")
		for _, s := range res.Gaps.Stale {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.FreshnessUnknown {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.SparseEvidence {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.SourceCoverage {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.TemporalState {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.ThinCoverage {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.CoverageHoles {
			fmt.Fprintf(w, "  · %s\n", s)
		}
		for _, s := range res.Gaps.RetrievalCaveats {
			fmt.Fprintf(w, "  · %s\n", s)
		}
	}
	fmt.Fprintln(w, "\n(Pass this evidence + gaps to your agent, or run `mora think … --json` for the synthesis prompt.)")
}
