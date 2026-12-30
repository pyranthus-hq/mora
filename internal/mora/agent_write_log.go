package mora

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/pyranthus-hq/mora/internal/atomicio"
	"github.com/pyranthus-hq/mora/internal/companion"
	indexstore "github.com/pyranthus-hq/mora/internal/index"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// agentWriteLogName is the plain-text, append-only audit log of agent writes.
// It lives at the vault root next to log.md, so it travels with the memories it
// describes. Each line carries a timestamp, the action (write or undo), the
// memory id, scope, source, caller and a one-line title — never body text
// beyond what the memory file already holds.
const agentWriteLogName = "agent-writes.log"

const agentWriteLogTitleRunes = 120

func agentWriteLogPath(cfg Config) string { return filepath.Join(cfg.VaultDir, agentWriteLogName) }

type agentCallerKey struct{}

// withAgentCaller names the surface an agent write arrived through
// ("mcp-stdio/<client>", "http", "companion", "approved-proposal").
func withAgentCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, agentCallerKey{}, caller)
}

func agentCallerFrom(ctx context.Context) string {
	if c, ok := ctx.Value(agentCallerKey{}).(string); ok && c != "" {
		return c
	}
	return "mcp"
}

// sanitizeCallerToken keeps a client-supplied name to a short, log-safe token.
func sanitizeCallerToken(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if b.Len() >= 64 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// agentLogTitle is the memory's title, or its first non-empty text line, as a
// single bounded line.
func agentLogTitle(m Memory) string {
	t := strings.TrimSpace(m.Title)
	if t == "" {
		for _, line := range strings.Split(m.Text, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				t = line
				break
			}
		}
	}
	t = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, t)
	if rs := []rune(t); len(rs) > agentWriteLogTitleRunes {
		t = string(rs[:agentWriteLogTitleRunes]) + "…"
	}
	return t
}

func agentWriteLogLine(now time.Time, action string, m Memory, caller string) string {
	source := m.Source
	if source == "" {
		source = "-"
	}
	return fmt.Sprintf("%s %s %s scope=%s source=%s caller=%s title=%s\n",
		now.Format(time.RFC3339), action, m.ID, logToken(m.Scope), logToken(source), logToken(caller), strconv.Quote(agentLogTitle(m)))
}

// logToken keeps a field whitespace-free so each line splits on spaces.
func logToken(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, s)
	if s == "" {
		return "-"
	}
	return s
}

func appendAgentWriteLog(cfg Config, now time.Time, action string, m Memory, caller string) error {
	return atomicio.AppendFile(agentWriteLogPath(cfg), agentWriteLogLine(now, action, m, caller))
}

// agentWriteLogged reports whether the audit log records an agent write of id.
func agentWriteLogged(cfg Config, id string) (bool, error) {
	f, err := os.Open(agentWriteLogPath(cfg))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		fields := strings.SplitN(sc.Text(), " ", 4)
		if len(fields) >= 3 && fields[1] == "write" && fields[2] == id {
			return true, nil
		}
	}
	return false, sc.Err()
}

// isAgentWrittenMemory is true for memories an agent wrote: the MCP and
// companion sources, or any id the audit log records as an agent write (an
// agent can set its own source label, so the log is the stronger witness).
func isAgentWrittenMemory(cfg Config, m Memory) (bool, error) {
	if m.Source == "mcp" || m.Source == companion.OriginCompanion {
		return true, nil
	}
	return agentWriteLogged(cfg, m.ID)
}

type undoReceipt struct {
	ID          string `json:"id"`
	Deleted     bool   `json:"deleted"`
	AgentWrite  bool   `json:"agent_write"`
	AuditLogged bool   `json:"audit_logged"`
}

// cmdUndo removes one agent-written memory through the same delete path as
// `mora delete`, then records the undo in the audit log. It refuses memories
// an agent did not write unless --force is given.
func cmdUndo(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("undo", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	force := fs.Bool("force", false, "remove a memory an agent did not write")
	jsonOut := fs.Bool("json", false, "json")
	if err := fs.Parse(flagsFirst(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: mora undo <memory-id> [--force] [--json]")
	}
	if err := refuseDashLedPositional("undo", "memory id", fs.Arg(0)); err != nil {
		return err
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	if err := cliDestructiveMutationAllowed(cfg, "undo"); err != nil {
		return err
	}
	m, err := findMemory(cfg, fs.Arg(0))
	if err != nil {
		return err
	}
	agent, logged, reconcile, err := undoMemory(ctx, cfg, m, *force, "", stderr)
	if err != nil {
		return err
	}
	var rerr error
	if *jsonOut {
		rerr = emitReceipt(stdout, "mora.undo", 1, undoReceipt{ID: m.ID, Deleted: true, AgentWrite: agent, AuditLogged: logged})
	} else {
		fmt.Fprintf(stdout, "undid %s (%s)\n", m.ID, agentLogTitle(m))
	}
	if reconcile {
		if err := reconcileAuthoredWrites(ctx, cfg); err != nil {
			fmt.Fprintf(stderr, "warning: memory removed and dropped from search, but full index reconciliation is pending: %v\n", err)
		}
	}
	return rerr
}

// undoMemory deletes one memory and appends the undo line. A non-empty
// expectSHA is the content hash of the file the owner saw: the core checks it
// and deletes while holding the shared saved-memory mutation guard.
func undoMemory(ctx context.Context, cfg Config, m Memory, force bool, expectSHA string, stderr io.Writer) (agent, logged, reconcile bool, err error) {
	err = withMemoryMutationGuard(cfg, m.ID, func() error {
		if expectSHA != "" {
			raw, rerr := os.ReadFile(m.Path)
			if rerr != nil {
				return rerr
			}
			if indexstore.ContentSHA256(raw) != expectSHA {
				return fmt.Errorf("memory %s changed after it was shown; nothing was done", m.ID)
			}
		}
		var agentErr error
		agent, agentErr = isAgentWrittenMemory(cfg, m)
		if agentErr != nil {
			return agentErr
		}
		if !agent && !force {
			return fmt.Errorf("refusing to undo %s: it was not written by an agent (source: %s); pass --force to remove it anyway", m.ID, m.Source)
		}
		reconcile, err = deleteMemoryFileLocked(ctx, cfg, m)
		if err != nil {
			if _, statErr := os.Stat(m.Path); errors.Is(statErr, os.ErrNotExist) {
				// The file is gone even though the index update failed: the undo
				// happened, so the audit log must say so.
				_ = appendAgentWriteLog(cfg, time.Now(), "undo", m, "cli")
			}
			return err
		}
		logged = true
		if lerr := appendAgentWriteLog(cfg, time.Now(), "undo", m, "cli"); lerr != nil {
			logged = false
			fmt.Fprintf(stderr, "warning: memory %s removed, but the undo could not be recorded in %s: %v\n", m.ID, agentWriteLogName, lerr)
		}
		return nil
	})
	return agent, logged, reconcile, err
}

// pendingMCPProposalCount counts staged propose-mode writes with no recorded
// decision.
func pendingMCPProposalCount(cfg Config) (int, error) {
	ps, err := listMCPWriteProposals(cfg)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range ps {
		d, err := readMCPProposalDecision(cfg, p.ID)
		if err != nil {
			return 0, err
		}
		if d == nil {
			n++
		}
	}
	return n, nil
}

// reviewNoticeBudget bounds the saved-note count so the notice can never hold a
// write or a session start. On a lock or a slow disk the notice is dropped.
const reviewNoticeBudget = 200 * time.Millisecond

// errIndexNotSettled means a pending index operation could make the saved count
// wrong, so no count is shown.
var errIndexNotSettled = errors.New("index has unfinished operations")

// unreviewedAgentNoteCounts returns how many agent notes wait for the owner:
// saved tentative memories and held MCP proposals. The saved count is one
// COUNT(*) over the memories table with a computed predicate, so it scans the
// table once. That is acceptable: it reads one short TEXT column from the
// index, never parses a memory file, and stops at reviewNoticeBudget. The
// index is opened read-only with a short busy timeout and is never rebuilt. A
// missing index, a lock, a timeout, or an index with unfinished write
// operations returns an error, and the caller shows no notice rather than a
// count that may be wrong. A friction record has no row unless normal search
// has it too (inSearchIndex), so routine agent logs do not raise the count.
func unreviewedAgentNoteCounts(ctx context.Context, cfg Config) (saved, held int, err error) {
	ctx, cancel := context.WithTimeout(ctx, reviewNoticeBudget)
	defer cancel()
	// A write marker not yet in its FTS-committed form (or a delete not yet
	// unlinked) means the index may disagree with the vault files.
	ops, err := listPendingOps(cfg)
	if err != nil {
		return 0, 0, err
	}
	for _, op := range ops {
		if !op.FTSCommitted && !op.Unlinked {
			return 0, 0, errIndexNotSettled
		}
	}
	// The later busy_timeout pragma overrides the 15 s one in the shared DSN.
	db, err := sql.Open("sqlite", roIndexDSN(cfg)+"&_pragma=busy_timeout(100)")
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	var v int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v); err != nil {
		return 0, 0, err
	}
	if v != indexSchemaVersion {
		return 0, 0, fmt.Errorf("index schema v%d, want v%d", v, indexSchemaVersion)
	}
	// instr is case-sensitive, like memory.IsTentative; LIKE is not.
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM memories WHERE instr(','||tags||',', ?) > 0`, ","+memory.TentativeTag+",").Scan(&saved); err != nil {
		return 0, 0, err
	}
	if held, err = pendingMCPProposalCount(cfg); err != nil {
		return 0, 0, err
	}
	return saved, held, nil
}

// reviewNotice is the one-line notice that agent notes wait for review. It is
// empty when nothing waits, and when a count fails: the notice must never fail
// the write, brief, hook or doctor call that carries it.
func reviewNotice(ctx context.Context, cfg Config) string {
	saved, held, err := unreviewedAgentNoteCounts(ctx, cfg)
	return reviewNoticeText(saved, held, err)
}

func reviewNoticeText(saved, held int, err error) string {
	if err != nil || saved+held == 0 {
		return ""
	}
	return fmt.Sprintf("Agent notes not reviewed: %d saved, %d held. The owner can run \"mora review\".", saved, held)
}

// mcpClientName reads clientInfo.name from an initialize request.
func mcpClientName(params json.RawMessage) string {
	var p struct {
		ClientInfo struct {
			Name string `json:"name"`
		} `json:"clientInfo"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	return sanitizeCallerToken(p.ClientInfo.Name)
}
