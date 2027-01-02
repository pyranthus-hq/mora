package mora

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/pyranthus-hq/mora/internal/activity"
	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memory"
)

func strArg(args map[string]any, key, def string) string     { return mcppkg.StringArg(args, key, def) }
func intArg(args map[string]any, key string, def int) int    { return mcppkg.IntArg(args, key, def) }
func boolArg(args map[string]any, key string, def bool) bool { return mcppkg.BoolArg(args, key, def) }

func contextDefaultTokens(c Config) int { return mcppkg.ContextDefaultTokens(c.ContextProfile) }
func contextMaxTokens(c Config) int     { return mcppkg.ContextMaxTokens(c.ContextProfile) }
func digestSnippetChars(c Config) int {
	return mcppkg.DigestSnippetChars(c.ContextProfile, digestSnippetLen)
}
func resolveContextBudgetTokens(c Config, n int) (int, int) {
	return mcppkg.ResolveContextBudgetTokens(c.ContextProfile, n)
}
func resolveContextBudget(c Config, n int) int {
	return mcppkg.ResolveContextBudget(c.ContextProfile, n)
}
func estimateTokensUsed(bytes int) int { return mcppkg.EstimateTokensUsed(bytes) }
func mcpEntityBudgetChars(c Config, n int) int {
	return mcppkg.EnvelopeBudgetChars(c.ContextProfile, n)
}
func mcpDigestBudgetChars(c Config, n int) int {
	return mcppkg.EnvelopeBudgetChars(c.ContextProfile, n)
}

func cmdMCP(ctx context.Context, args []string, stdout, stderr io.Writer, stdin io.Reader) error {
	if a, ok := parseMCPServeArgs(args); len(args) >= 1 && args[0] == "serve" && ok {
		if a.hasDir {
			ctx = withMCPServeProject(ctx, a.dir, stderr)
		}
		if a.workspace {
			ctx = withMCPWorkspace(ctx)
		}
		if !a.hasProfile {
			return serveMCP(ctx, stdout, stdin)
		}
		return serveMCPProfile(ctx, a.profile, stdout, stdin)
	}
	if len(args) >= 1 && args[0] == "serve-http" {
		return cmdMCPServeHTTP(ctx, args[1:], stdout, stderr)
	}
	if len(args) >= 2 && args[0] == "proposals" {
		return cmdMCPProposals(ctx, args[1:], stdout, stderr)
	}
	return errors.New("usage: mora mcp serve [--profile NAME] [--project-dir DIR] [--workspace] | mora mcp serve-http [--port N] [--allow-host HOST] | mora mcp proposals <list|show ID|approve ID|reject ID>")
}

// activeAgentProfile reads the store and returns the unrevoked profile `name`.
func activeAgentProfile(ctx context.Context, name string) (agentProfile, error) {
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return agentProfile{}, err
	}
	store, err := loadAgentsStore(cfg)
	if err != nil {
		return agentProfile{}, err
	}
	return store.active(name)
}

// serveMCPProfile is `mora mcp serve --profile NAME`: stdio MCP bound to one
// agent profile for the whole session (#539). A revoked or unknown profile
// refuses to start rather than falling back to the unprofiled server, and the
// profile is read again for every request, so revocation is immediate.
func serveMCPProfile(ctx context.Context, name string, stdout io.Writer, stdin io.Reader) error {
	if _, err := activeAgentProfile(ctx, name); err != nil {
		return err
	}
	// Same lifecycle as serveMCP: exit when the client dies, and let a rebuild
	// the session triggered finish first.
	defer watchParent(os.Stderr)()
	err := mcppkg.Serve(ctx, stdout, stdin, mcpMaxRequestBytes, func(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
		// The store is read again for every request, as serve-http does, so a
		// revoke or an update reaches a live session on its next call.
		current, err := activeAgentProfile(ctx, name)
		if err != nil {
			return jsonRPCError(req.ID, -32001, err.Error())
		}
		return handleAgentMCP(withAgentProfile(ctx, current), current, req)
	})
	waitForAuthoredReconciles(5 * time.Minute)
	return err
}

// Seams for the parent-death watchdog.
var (
	getppid             = os.Getppid
	exitFn              = os.Exit
	parentWatchInterval = 2 * time.Second
	parentWatchGOOS     = runtime.GOOS
)

// watchParent exits when the client that launched us dies and we get reparented. Exiting releases the
// SQLite lock and SQLite rolls back the open transaction; Markdown writes are temp+link atomic and dirty
// markers are retired by the next rebuild. The returned func stops the watch.
// shortcut: Windows has no reparenting signal here, so it is skipped; upgrade by watching the parent handle.
func watchParent(stderr io.Writer) func() {
	orig := getppid()
	if parentWatchGOOS == "windows" || orig <= 1 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(parentWatchInterval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if getppid() != orig {
					fmt.Fprintln(stderr, "mora mcp serve: client process exited; shutting down")
					// Exiting mid-rebuild would leave a dead receipt; bounded like serveMCP's drain.
					waitForAuthoredReconciles(5 * time.Minute)
					exitFn(0)
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

func serveMCP(ctx context.Context, stdout io.Writer, stdin io.Reader) error {
	defer watchParent(os.Stderr)()
	// The audit log names the client that wrote, from initialize's clientInfo.
	caller := "mcp-stdio"
	err := mcppkg.Serve(ctx, stdout, stdin, mcpMaxRequestBytes, func(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
		if req.Method == "initialize" {
			if name := mcpClientName(req.Params); name != "" {
				caller = "mcp-stdio/" + name
			}
		}
		return handleMCP(withAgentCaller(ctx, caller), req)
	})
	// The client is gone, but a rebuild it triggered may be mid-flight; exiting
	// now would kill it and leave a stalled receipt. Bounded so a stuck rebuild
	// cannot turn this into a zombie server.
	waitForAuthoredReconciles(5 * time.Minute)
	return err
}

// contextDefaultTokens resolves the ContextProfile to the default token budget
// used when a caller passes no max_tokens: small=3000, default=6000,
// large=12000. Unknown values fall back to the default (never zero).

// contextMaxTokens resolves the ContextProfile to the per-call max_tokens
// ceiling: small/default keep the 20k guardrail (one tool result must not
// dominate a normal agent window); large opts into 50k — the user choosing
// "large" is explicitly trading window headroom for denser single-call context.

// digestSnippetChars resolves the ContextProfile to the digest per-item
// snippet length: small=120, default=200 (digestSnippetLen), large=400. The
// large profile exists precisely so conversation tails (the user's own
// replies) survive the clip — see digestItemFor.

// budgetUnitTokens is stamped on every budget-bounded MCP/CLI JSON envelope so
// consumers can verify the knob unit (#69).
const budgetUnitTokens = "tokens"

// resolveContextBudgetTokens clamps a requested token budget and returns both
// the token count and its char equivalent. Non-positive requests fall back to the
// profile default; over-ceiling requests clamp to contextMaxTokens. Clamping
// happens BEFORE the *charsPerToken conversion so an arbitrarily large max_tokens
// cannot overflow.

// resolveContextBudget converts a requested token budget (the context_memory
// max_tokens arg) into a character budget for buildContext.

// estimateTokensUsed converts a byte count to the codebase's token heuristic.

// mcpEntityBudgetChars converts max_tokens into a compact dossier byte budget,
// accounting for the CallToolResult envelope inflation (same divisor as digest).

// mcpDigestBudgetChars converts a requested max_tokens into a COMPACT-payload byte
// budget for digestMCPPayload such that the doubled+indented envelope stays under
// the token ceiling. resolveContextBudget clamps the request to [6000,20000]
// tokens; we divide by the envelope inflation factor so the on-the-wire envelope
// (what the T0 gate measures) respects the ceiling while the knob still scales
// (a 20k request yields a strictly larger compact budget than the 6k default).
func handleMCP(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
	var err error
	// Roots are a post-initialization client request. A strict client may refuse
	// roots/list until it receives a complete handshake, so initialize must stay
	// valid even when a managed workspace has no usable roots yet.
	if req.Method != "initialize" {
		if ctx, err = withMCPWorkspaceProject(ctx); err != nil {
			return mcpWorkspaceUnavailableResponse(ctx, req)
		}
	}
	return mcppkg.Dispatch(ctx, req,
		func() any {
			cfg, err := loadConfigFor(ctx)
			policy := configMCPWritePolicy(cfg)
			return withProjectInstruction(ctx, mcppkg.InitializeResult(BuildVersion, policy, err == nil), err == nil, policy)
		},
		func() any { return map[string]any{"tools": mcppkg.RenderTools(mcpSessionToolCatalog(ctx))} },
		func(ctx context.Context, name string, args map[string]any) any {
			return invokeMCPTool(ctx, name, args).result()
		},
	)
}

func mcpWorkspaceUnavailableResponse(ctx context.Context, req jsonRPCRequest) jsonRPCResponse {
	return mcppkg.Dispatch(ctx, req,
		func() any {
			cfg, err := loadConfigFor(ctx)
			return mcppkg.InitializeResult(BuildVersion, configMCPWritePolicy(cfg), err == nil)
		},
		func() any { return map[string]any{"tools": []any{}} },
		func(context.Context, string, map[string]any) any {
			return toCallToolResult(nil, errMCPWorkspaceUnavailable)
		},
	)
}

func mcpSessionToolCatalog(ctx context.Context) []mcppkg.ToolDefinition {
	catalog := mcppkg.ToolCatalog()
	profile, profiled := agentProfileFrom(ctx)
	out := make([]mcppkg.ToolDefinition, 0, len(catalog))
	for _, tool := range catalog {
		if !mcpProjectAllowsTool(ctx, tool.Name) || (profiled && !profile.allowsTool(tool.Name)) {
			continue
		}
		out = append(out, tool)
	}
	if _, project := mcpProjectFrom(ctx); project && mcpWorkspaceManaged(ctx) {
		// Project sessions deliberately present a bounded, governed subset.
		order := map[string]int{"search_memory": 0, "read_memory": 1, "context_memory": 2, "write_memory": 3, "brief": 4, "discover_resources": 5, "submit_resource": 6}
		sort.SliceStable(out, func(i, j int) bool { return order[out[i].Name] < order[out[j].Name] })
	}
	return out
}

// toCallToolResult wraps a tool's native return value in a spec-compliant MCP
// CallToolResult. The payload is JSON-encoded into a text content block (the
// shape strict clients like Codex read — a bare []Memory/map is rejected as an
// "unexpected response type") and, when object-shaped, mirrored into
// structuredContent for clients that consume machine-readable output. A tool
// error is returned as isError:true content rather than a JSON-RPC error, so the
// calling agent's tool loop stays alive and can react to the message.
func toCallToolResult(v any, err error) map[string]any { return mcppkg.CallToolResult(v, err) }

// mcpToolDef is one MCP tool's registry entry — the SINGLE source both
// tools/list (via mcpTool) and callMCPTool derive from (C3 ▸R2: MCP had THREE
// hand-lists before this — the tools/list literal, the callMCPTool switch, and
// httpCallAllowed — so a tool could silently ship in one and not another). It
// also doubles as the completeness registry TestEverySurfaceCarriesHealth
// enumerates: every entry here is driven through its real dispatcher
// (callMCPTool), never a helper-level unit test.
type mcpToolDef struct {
	Name        string
	Description string
	Params      []mcpParam
	Handler     func(ctx context.Context, cfg Config, args map[string]any) (any, error)
}

// mcpToolRegistry is the derived source of truth for every MCP tool. Order is
// preserved in tools/list for readability; callMCPTool derives its dispatch map
// from this slice (mcpToolIndex), so a tool added here needs no second edit.
var mcpToolHandlers = map[string]func(context.Context, Config, map[string]any) (any, error){
	"write_memory":       mcpWriteMemory,
	"read_memory":        mcpReadMemory,
	"search_memory":      mcpSearchMemory,
	"calendar_events":    mcpCalendarEvents,
	"list_memory":        mcpListMemory,
	"delete_memory":      mcpDeleteMemory,
	"context_memory":     mcpContextMemory,
	"think":              mcpThink,
	"list_entities":      mcpListEntities,
	"get_entity":         mcpGetEntity,
	"digest":             mcpDigest,
	"brief":              mcpBrief,
	"meeting_prep":       mcpMeetingPrep,
	"discover_resources": mcpDiscoverResources,
	"submit_resource":    mcpSubmitResource,
}

// mcpToolRegistry binds package-owned public metadata to Mora-owned handlers.
var mcpToolRegistry = bindMCPTools(mcppkg.ToolCatalog(), mcpToolHandlers)

func bindMCPTools(catalog []mcppkg.ToolDefinition, handlers map[string]func(context.Context, Config, map[string]any) (any, error)) []mcpToolDef {
	defs := make([]mcpToolDef, 0, len(catalog))
	seen := make(map[string]bool, len(catalog))
	for _, meta := range catalog {
		if seen[meta.Name] {
			panic("duplicate MCP tool metadata: " + meta.Name)
		}
		seen[meta.Name] = true
		handler, ok := handlers[meta.Name]
		if !ok {
			panic("missing MCP tool handler: " + meta.Name)
		}
		defs = append(defs, mcpToolDef{Name: meta.Name, Description: meta.Description, Params: meta.Params, Handler: handler})
	}
	for name := range handlers {
		if !seen[name] {
			panic("MCP tool handler has no metadata: " + name)
		}
	}
	return defs
}

// mcpToolIndex is the name->def lookup callMCPTool dispatches through, built
// once from mcpToolRegistry.
var mcpToolIndex = buildMCPToolIndex(mcpToolRegistry)

func buildMCPToolIndex(defs []mcpToolDef) map[string]mcpToolDef {
	idx := make(map[string]mcpToolDef, len(defs))
	for _, d := range defs {
		idx[d.Name] = d
	}
	return idx
}

// mcpToolNames returns every registered tool name, sorted — the completeness
// registry TestEverySurfaceCarriesHealth walks (C3 ▸R2).
func mcpToolNames() []string {
	names := make([]string, 0, len(mcpToolRegistry))
	for _, d := range mcpToolRegistry {
		names = append(names, d.Name)
	}
	sort.Strings(names)
	return names
}

func callMCPTool(ctx context.Context, name string, args map[string]any) (any, error) {
	inv := invokeMCPTool(ctx, name, args)
	// Internal and loopback-HTTP callers consume the native value rather than a
	// CallToolResult. Assemble the identical envelope once for local measurement
	// so every registered dispatcher call still emits one output_bytes event.
	_ = inv.result()
	return inv.value, inv.err
}

// mcpWriteClock is the single logical clock for one write_memory call. Tests
// pin it to prove byte/token ceilings against a deterministic real MCP
// mutation; production leaves it as time.Now. Index bookkeeping retains its
// separate indexClock because that clock owns durable pending/index stamps.
var mcpWriteClock = time.Now

func mcpWriteMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	return mcpWriteMemoryWith(ctx, cfg, args)
}

// mcpWriteDisplayMemory keeps the persisted absolute path private and makes
// the bounded MCP response independent of the caller's vault-root length.
func mcpWriteDisplayMemory(cfg Config, m Memory) Memory {
	if rel, err := filepath.Rel(cfg.VaultDir, m.Path); err == nil && filepath.IsLocal(rel) {
		m.Path = filepath.ToSlash(rel)
	}
	return m
}

// mcpWriteMemoryWith is mcpWriteMemory with the governed create's options.
//
// The split exists because the MCP tool table pins the handler signature, so the
// option cannot be a fourth parameter on the handler itself. mcpWriteMemory
// stays exactly that handler and passes no options; the companion capture path
// (graph node N21) calls this form with withExplicitMemoryID so the vault write
// is exactly-once. Everything after the create is identical for both callers,
// which is the point: there is ONE governed write path, not two.
//
// A pinned id that is already published returns errMemoryAlreadyExists along
// with the memory, and the index reflection below is skipped: the memory is
// already in the vault and already covered by whatever indexed it the first
// time, so re-upserting it would be work with no claim behind it.
func mcpWriteMemoryWith(ctx context.Context, cfg Config, args map[string]any, opts ...createOption) (any, error) {
	now := mcpWriteClock()
	m, err := mcpMemoryFromArgs(args, now)
	if err != nil {
		return nil, err
	}
	if err := validateDispositionPublish(cfg, m); err != nil {
		return nil, err
	}
	if m.Meta[frictionArg] != nil {
		if err := validateFrictionParent(cfg, m); err != nil {
			return nil, err
		}
		r, err := frictionFromMemory(m)
		if err != nil {
			return nil, err
		}
		identity := r.SourceID
		if identity == "" {
			identity = newID()
		}
		opts = append([]createOption{withExplicitMemoryID(frictionID(m.Scope, r.Kind, identity))}, opts...)
	}
	// Create-exclusive publish: concurrent write_memory calls that mint the
	// same id never clobber each other (os.Link fails EEXIST → re-mint). This
	// is the server's most concurrent write path — N agents writing at once.
	// createMemory sets m.ID and m.Path.
	var op pendingOp
	if m, op, err = createMemory(ctx, cfg, m, opts...); err != nil {
		if errors.Is(err, errMemoryAlreadyExists) {
			// The pinned id was already published. The caller asked for the
			// memory to exist, and it does; saying so is the successful answer.
			return map[string]any{"memory": m, "already_published": true, "health": compactHealthOf(cfg, now)}, nil
		}
		return nil, err
	}
	// Audit: every agent write that reaches the vault leaves one line in
	// agent-writes.log, so it can be reviewed and reversed with `mora undo`.
	// The memory is already durable; a failed append warns, never fails the
	// write (a retry would mint a duplicate).
	if lerr := appendAgentWriteLog(cfg, now, "write", m, agentCallerFrom(ctx)); lerr != nil {
		fmt.Fprintf(os.Stderr, "warn: memory %s saved, but %s could not be appended: %v\n", m.ID, agentWriteLogName, lerr)
	}
	m = decorateDecision(m, now)
	// The vault write succeeded (vault is truth; the index is a derived
	// cache). Reflect just this one memory into the index (O(1)) instead of a
	// full vault rebuild, so concurrent write_memory calls don't serialize
	// whole-vault rebuilds. A failed index update must SURFACE — as a degraded
	// SUCCESS, never an isError result: signaling failure for a write that stuck
	// invites the client to retry, and each retry mints a fresh server-side
	// ID (N retries = N duplicate memories). The structured result keeps
	// the saved memory + its ID so the client has nothing to re-send.
	// (delete_memory below is the deliberate asymmetry: its retry is
	// harmless, and serving deleted content warrants the loud error.)
	//
	// health (C1/C3): write_memory is a mutation, not a read — but the caller
	// still needs to know the vault it just wrote into is otherwise healthy
	// (or not), so both the plain-success and the degraded-success shape carry
	// the SAME bounded envelope under the "memory" key (Open Q1 shape).
	searchable := inSearchIndex(cfg, m)
	notice := func(res map[string]any) map[string]any {
		if !searchable {
			res["find_with"] = "mora friction recall " + m.ID
		}
		if n := reviewNotice(ctx, cfg); n != "" {
			res["review_notice"] = n
		}
		return res
	}
	if rerr := indexUpsert(ctx, cfg, m); rerr != nil {
		// Degraded SUCCESS — the op REMAINS so the index reads dirty (A2), now
		// backed by durable state instead of one lost warning string. The
		// reconcile still runs, so the write is covered without a manual rebuild.
		scheduleAuthoredReconciliation(cfg)
		return notice(map[string]any{
			"memory":      m,
			"index_stale": true,
			"warning":     fmt.Sprintf("memory %s saved, but the search index could not be updated: %v — run `mora index rebuild` (do NOT retry the write; it is saved)", m.ID, rerr),
			"health":      compactHealthOf(cfg, now),
		}), nil
	}
	// The request path ends after the durable FTS upsert: the write is searchable
	// now. Its marker stays until the coalesced background reconcile (or the
	// scheduled rebuild) catches graph/vector/commitment up, but in its
	// FTS-committed form, so health reads refreshing instead of dirty and nothing
	// tells the caller to run a rebuild that would collide with that reconcile.
	if authoredWriteProjectionPending(cfg, op) {
		if merr := markFTSCommitted(cfg, op); merr != nil {
			// The marker keeps its dirty form, which is the safe direction.
			fmt.Fprintf(os.Stderr, "warn: could not record the committed FTS row for %s: %v\n", m.ID, merr)
		}
		scheduleAuthoredReconciliation(cfg)
		// searchable=true plus health.index "refreshing" is the whole account.
		// Every byte here rides the tightest MCP ceiling (write_memory 1500 tok
		// with a max-cap banner), so the response carries no second flag that
		// restates what health.index already says.
		return notice(map[string]any{"memory": m, "searchable": searchable, "health": compactHealthOf(cfg, now)}), nil
	}
	// A covering rebuild (the cold-start delegate, or a concurrent rebuild that
	// parsed this file) already retired the marker: searchable and fully indexed.
	return notice(map[string]any{"memory": m, "searchable": searchable, "health": compactHealthOf(cfg, now)}), nil
}

// mcpMemoryFromArgs validates and shapes a write_memory request without
// mutating the vault. The propose policy uses the same validation before it
// persists a pending candidate, so approval cannot reveal a second, looser
// interpretation of the request.
func mcpMemoryFromArgs(args map[string]any, now time.Time) (Memory, error) {
	if raw := strArg(args, frictionArg, ""); raw != "" {
		return frictionMemory(args, raw)
	}
	return mcppkg.MemoryFromArgs(args, now, decisionValidityFromFlags)
}

func mcpReadMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	retrievalStarted := time.Now()
	m, err := findMemory(cfg, strArg(args, "id", ""))
	if err != nil {
		if mcpWorkspaceManaged(ctx) {
			recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
			recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
			return nil, fmt.Errorf("memory %q not found", strArg(args, "id", ""))
		}
		// Same read-only shared-corpus fallback as `mora read`: search
		// returns shared ids with 240-rune snippets, so read_memory is the
		// documented expansion path for them too.
		if sm, ok := findSharedMemory(cfg, strArg(args, "id", "")); ok {
			// Issue #243, P2-1 — evidence_ref is derived ONLY from the LOCAL
			// vault's own gmail_segments index; a shared memory has no such
			// projection to narrow into. Fail closed explicitly rather than
			// silently ignoring evidence_ref and returning the shared
			// memory's untouched full body.
			if strArg(args, "evidence_ref", "") != "" {
				retrieval := time.Since(retrievalStarted)
				recordMCPPhases(ctx, retrieval, 0)
				recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
				return nil, fmt.Errorf("evidence_ref is not supported for memory %q resolved via the shared-corpus fallback — evidence segments are derived from the local vault's own index only", strArg(args, "id", ""))
			}
			retrieval := time.Since(retrievalStarted)
			assemblyStarted := time.Now()
			result := mcpReadMemoryResult(cfg, sm, args)
			assembly := time.Since(assemblyStarted)
			recordMCPPhases(ctx, retrieval, assembly)
			recordMCPUsage(ctx, cfg, readUsageEvent(args, result, true))
			return result, nil
		}
		recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
		recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
		return nil, err
	}
	if !mcpProjectAllowsMemory(ctx, m) {
		recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
		recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
		return nil, fmt.Errorf("memory %q not found", strArg(args, "id", ""))
	}
	// Issue #243 — evidence_ref narrows the read target to ONE derived Gmail
	// segment (DQ6, section 2). The segment DB lookup belongs to #245's
	// retrieval phase alongside findMemory; only bounded-read/receipt shaping
	// belongs to assembly.
	evidenceRef := strArg(args, "evidence_ref", "")
	var evidenceSegment gmailSegmentRow
	if evidenceRef != "" {
		var refErr error
		evidenceSegment, refErr = lookupReadMemoryEvidenceRef(ctx, cfg, m, evidenceRef)
		if refErr != nil {
			recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
			recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
			return nil, refErr
		}
		if evidenceSegment.MemoryID != m.ID {
			// The message moved to an archive record of the same conversation.
			m, err = findMemory(cfg, evidenceSegment.MemoryID)
			if err == nil && !mcpProjectAllowsMemory(ctx, m) {
				err = fmt.Errorf("memory %q not found", strArg(args, "id", ""))
			}
			if err != nil {
				recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
				recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
				return nil, err
			}
		}
	}
	// Corrections go on the record that leaves for the agent, so this comes after the
	// move to an archive record.
	decorated, err := decorateDispositions(cfg, []Memory{m}, time.Now())
	if err != nil {
		recordMCPPhases(ctx, time.Since(retrievalStarted), 0)
		recordMCPUsage(ctx, cfg, readUsageEvent(args, nil, false))
		return nil, err
	}
	m = decorated[0]
	retrieval := time.Since(retrievalStarted)
	assemblyStarted := time.Now()
	var result map[string]any
	if evidenceRef != "" {
		result = shapeReadMemoryEvidenceRef(cfg, m, evidenceSegment, args)
	} else {
		result = mcpReadMemoryResult(cfg, m, args)
	}
	assembly := time.Since(assemblyStarted)
	recordMCPPhases(ctx, retrieval, assembly)
	recordMCPUsage(ctx, cfg, readUsageEvent(args, result, true))
	return result, nil
}

// mcpReadMemoryResult shapes the read_memory response. The parameter-free
// path (no match/max_tokens/occurrence) returns exactly {"memory","health"}.
// memory.text is the whole stored body; only a chat differs from the file:
// memory.Spoken adds the time and the speaker to each message, and moves the
// message_evidence offsets to match. They fit memory.text, not the file. Any of the three #242 knobs being present opts into bounded mode
// (internal/mcp/read_bounded.go), which replaces memory.text with a centred excerpt and
// adds the sibling "receipt" key — never a second "excerpt" field, so every
// caller keeps reading the body from memory.text.
func mcpReadMemoryResult(cfg Config, m Memory, args map[string]any) map[string]any {
	m = memory.WithProvenance(m)
	if !boundedReadRequested(args) {
		return addDispositionTargetReceipt(map[string]any{"memory": memory.Spoken(m), "health": compactHealthOf(cfg, time.Now())}, m)
	}
	shaped, receipt := applyBoundedRead(m, args)
	return addDispositionTargetReceipt(map[string]any{"memory": shaped, "health": compactHealthOf(cfg, time.Now()), "receipt": receipt}, m)
}

func addDispositionTargetReceipt(result map[string]any, m Memory) map[string]any {
	if m.Type != "correction" || m.Meta == nil {
		return result
	}
	target, ok := m.Meta["target"].(string)
	if !ok || target == "" {
		return result
	}
	if existing, ok := result["receipt"].(mcppkg.BoundedReadReceipt); ok {
		existing.Target = target
		result["receipt"] = existing
	} else {
		result["receipt"] = map[string]any{"target": target}
	}
	return result
}

func mcpSearchMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	// #241: since_hours reads briefClock() — the SAME test-injectable clock var
	// digest/brief already use for their own since-days/since-hours cutoffs
	// (mora.go) — never a bare time.Now(), so a single call sees one
	// consistent, pinnable clock across every retrieval arm.
	now := briefClock()
	query := strArg(args, "query", "")
	scope := strArg(args, "scope", "")
	limit := intArg(args, "limit", mcpSearchDefaultLimit)
	// #241: optional trusted-source/time-window filters, validated up front and
	// fail-closed (never a silent no-filter) on an unrecognized source or a
	// since_hours that is not a positive integer.
	filters, ferr := parseSearchFilters(args, now)
	if ferr != nil {
		return nil, ferr
	}
	if p, ok := agentProfileFrom(ctx); ok {
		filters = p.authorize(filters)
	}
	filters, ferr = mcpProjectFilter(ctx, scope, filters)
	if ferr != nil {
		return nil, ferr
	}
	// #238: defaultSearchForMCP (not the plain defaultSearch every other call
	// site uses) so the confidence envelope below can consume the ACTUAL
	// routing decision + retrieval trace this call already computed, instead
	// of re-probing chooseEmbedderFor or re-running the whole hybrid pipeline
	// a second time.
	retrievalStarted := time.Now()
	sr, err := defaultSearchForMCP(ctx, cfg, query, scope, limit, filters)
	retrieval := time.Since(retrievalStarted)
	res := diversifyEvidence(sr.Results)
	if err == nil && len(res) > 0 {
		res, err = decorateExplicitCorrections(cfg, res, now, filters)
	}
	// Say where each row came from. The kind is derived here, at the boundary
	// where the rows leave for an agent, so no writer can set it and nothing is
	// written back to the vault.
	res = withProvenance(res)
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "search_memory", Query: query, Scope: scope, Results: len(res), Millis: time.Since(start).Milliseconds()})
	if err != nil {
		recordMCPPhases(ctx, retrieval, 0)
		return nil, err
	}
	assemblyStarted := time.Now()
	// Honest-snapshot contract on the primary query surface: every search
	// answer carries the per-source last_synced map (same shape as
	// context_memory's), so the agent can qualify answers with data age
	// instead of presenting a stale vault as live.
	//
	// Aggregate byte budget (B2): snippetMemories caps each row, but a large
	// `limit` could still ship an array that dominates the MCP window — so
	// trim the total to searchMemoryResultsBudgetBytes on whole-Memory
	// boundaries, and report the cut honestly (results_truncated) rather than
	// silently dropping matches.
	// Reserve room inside the same 8K-token envelope for the evidence manifest
	// and ranking receipt. Those receipts must cover every kept row, so trimming
	// the row prefix is the only honest way to enforce the aggregate ceiling.
	const evidenceAwareResultsBudgetBytes = 6000
	budgeted, dropped := budgetSearchResults(snippetMemories(res, query), evidenceAwareResultsBudgetBytes)
	// freshness (Gate 1) stays as a documented deprecated alias for one
	// release alongside the new typed `health` (C1/C4, Open Q1) — health.index
	// is what freshness never had: a dirty/failed INDEX distinct from a stale
	// SOURCE.
	//
	// #241: when a source filter is active, health is scoped the SAME way
	// confidence's missing_sources is below — a source the caller explicitly
	// excluded must not drag the always-present health banner into
	// degraded/unhealthy (compactHealthFiltered, search_filters.go). Reuses
	// the SAME `now` captured once above (briefClock()) rather than a fresh
	// time.Now() — one consistent instant for every filter-related signal
	// this call computes.
	health := compactHealthOf(cfg, now)
	if filters.Source != "" {
		health = compactHealthFiltered(cfg, now, filters)
	}
	out := map[string]any{"results": budgeted, "freshness": sourceFreshness(cfg), "health": health}
	manifest := evidenceManifest(budgeted, res)
	out["evidence_manifest"] = manifest
	links := make([]string, 0, len(manifest))
	for _, entry := range manifest {
		if entry.IngestCorrelationID != "" {
			links = append(links, entry.IngestCorrelationID)
		}
	}
	queryID := queryCorrelationID(query, links)
	_ = appendTraceEvent(cfg, traceEvent{CorrelationID: queryID, Stage: traceStageQuery, Status: "completed", Links: links})
	out["query_correlation_id"] = queryID
	out["ranking"] = rankingReceipts(budgeted, sr.Trace, sr.ScoreFused)
	if dropped > 0 {
		out["results_truncated"] = dropped
	}
	// Packet H5: surface any subscription that is degraded/failed/never so an
	// unhealthy share is visible (never silently dropped). Additive key on the
	// same envelope PR 2 introduces — neither reshapes the other's field.
	if su := sharesUnhealthy(cfg, time.Now()); len(su) > 0 {
		out["shares_unhealthy"] = su
	}
	// Issue #238: opt-in confidence envelope, per-call boolean arg mirroring
	// digest/brief's `envelope` gate. OFF (default/omitted/false) leaves the
	// payload byte-identical to today's shape (confidence_contract_test.go's
	// TestConfidenceSearchMemoryKnobOffByteIdentical). Scoped over `budgeted`
	// — the actual RETURNED set — per the frozen contract.
	if boolArg(args, "confidence", false) {
		conf := searchConfidenceFor(ctx, cfg, budgeted, sr.ScoreFused, sr.Results, sr.Local, sr.Trace,
			query, now, filters.NormalizedSource(), contextIntentOf(query) == contextIntentCurrentState)
		// #241/#238 interaction: a source excluded by an active source filter
		// is a caller choice, not a coverage gap — recompute missing_sources/
		// health_impact over the filter-narrowed population (confidence.go's
		// confidenceSourceGaps/searchConfidence are UNTOUCHED; this overwrites
		// the two fields after the fact, search_filters.go's filteredMissingSources).
		// SAME captured `now` as above.
		out["confidence"] = conf
	}
	// #241: the "filters" receipt appears ONLY when at least one filter was
	// actually supplied — omitted params stay byte-identical to pre-#241
	// output (filters_contract_test.go's ByteIdenticalWhenOmitted pins).
	if r := filters.Receipt(); r != nil {
		out["filters"] = r
	}
	if len(filters.ExcludeDispositions) > 0 {
		out["excluded_by_disposition"] = sr.ExcludedByDisposition
		out["exclusion_count_basis"] = "unexcluded-ranked-page"
	}
	// #241 acceptance: "Health/confidence output distinguishes
	// excluded_by_filter from unavailable/unhealthy sources" — an explicit
	// top-level marker, present only when the source filter actually excludes
	// an enabled source (search_filters.go's excludedByFilterSources).
	if filters.Source != "" {
		if excl := excludedByFilterSources(cfg, now, filters); len(excl) > 0 {
			out["excluded_by_filter"] = excl
		}
	}
	recordMCPPhases(ctx, retrieval, time.Since(assemblyStarted))
	return out, nil
}

func mcpListMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	now := briefClock()
	start := time.Now()
	hours, err := parseActivityHours(args, true, now)
	if err != nil {
		return nil, err
	}
	includeAuthored := false
	if value, exists := args["include_authored_writes"]; exists {
		var ok bool
		includeAuthored, ok = value.(bool)
		if !ok {
			return nil, fmt.Errorf("include_authored_writes must be a boolean")
		}
	}
	if includeAuthored && hours == 0 {
		return nil, fmt.Errorf("include_authored_writes requires event_since_hours")
	}
	filterArgs := map[string]any{}
	if source, ok := args["source"]; ok {
		filterArgs["source"] = source
	}
	filter, err := parseSearchFilters(filterArgs, now)
	if err != nil {
		return nil, err
	}
	if p, ok := agentProfileFrom(ctx); ok {
		filter = p.authorize(filter)
	}
	filter, err = mcpProjectFilter(ctx, strArg(args, "scope", ""), filter)
	if err != nil {
		return nil, err
	}
	limit := intArg(args, "limit", 10)
	if hours > 0 {
		if value, ok := args["limit"]; ok {
			parsed, e := boundedActivityInt(value, 1000, "event list limit")
			if e != nil {
				return nil, e
			}
			limit = parsed
		}
	}
	retrievalStarted := time.Now()
	res, err := listActivityMemories(cfg, strArg(args, "scope", ""), limit, filter, hours, now, activity.Options{IncludeAuthoredWrites: includeAuthored})
	if err == nil {
		res, err = decorateDispositions(cfg, res, now, filter)
	}
	retrieval := time.Since(retrievalStarted)
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "list_memory", Scope: strArg(args, "scope", ""), Results: len(res), Millis: time.Since(start).Milliseconds()})
	if err != nil {
		recordMCPPhases(ctx, retrieval, 0)
		return nil, err
	}
	assemblyStarted := time.Now()
	// decorateBrowseRecency runs BEFORE snippetMemories, which drops Meta — the
	// source of event_start/source_created_at (#218).
	// Say where each row came from BEFORE the byte budget, on the same
	// boundary search_memory uses, so the field is paid for rather than added
	// to an already-full payload. A browse row is the same claim a search row
	// is, and an agent reading a list has the same reason to know who wrote it.
	// Trust is derived before the snippet flattens the text its digest covers.
	budgeted, dropped := budgetSearchResults(snippetMemories(withProvenance(decorateBrowseRecency(res)), ""), searchMemoryResultsBudgetBytes)
	out := map[string]any{"memories": budgeted, "health": compactHealthOf(cfg, now)}
	if filter.Source != "" {
		out["source"] = filter.Source
		out["health"] = compactHealthFiltered(cfg, now, filter)
	}
	if includeAuthored {
		out["include_authored_writes"] = true
	}
	if hours > 0 {
		out["source"] = filter.Source
		out["event_since_hours"] = hours
		out["order"] = "source-event"
		out["window_from"], out["window_to"] = activityWindowBounds(now, hours)
		if _, alias := args["since_hours"]; alias {
			out["since_hours"] = hours
		}
	}
	if dropped > 0 {
		out["memories_truncated"] = dropped
	}
	recordMCPPhases(ctx, retrieval, time.Since(assemblyStarted))
	return out, nil
}

func mcpContextMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	// #241: same briefClock() seam as mcpSearchMemory — see its comment.
	now := briefClock()
	scope := strArg(args, "scope", "")
	query := strArg(args, "query", "")
	tokenBudget, charBudget := resolveContextBudgetTokens(cfg, intArg(args, "max_tokens", 0))
	filters, ferr := parseSearchFilters(args, now)
	if ferr != nil {
		return nil, ferr
	}
	filters, ferr = mcpProjectFilter(ctx, scope, filters)
	if ferr != nil {
		return nil, ferr
	}
	retrievalStarted := time.Now()
	var items []Memory
	var commitments []Commitment
	intent := contextIntentGeneric
	var err error
	if query != "" {
		items, commitments, intent, err = contextQueryData(ctx, cfg, query, scope, 10, filters, now)
	} else {
		items, err = listMemories(cfg, scope, 10, filters)
	}
	retrieval := time.Since(retrievalStarted)
	if err != nil {
		recordMCPPhases(ctx, retrieval, 0)
		return nil, err
	}
	assemblyStarted := time.Now()
	if intent != contextIntentOpenLoops && len(items) > 0 {
		items, err = decorateExplicitCorrections(cfg, items, now, filters)
		if err != nil {
			recordMCPPhases(ctx, retrieval, time.Since(assemblyStarted))
			return nil, err
		}
	}
	// The hybrid path already points a row at a newer related record from its
	// deeper pool. The current-state and no-query paths do not, so run the same
	// conservative pass over what this call retrieved. It only adds pointers.
	items = annotateLaterRelated(items)
	var shared *sharedCorporaPointer
	if query == "" || intent != contextIntentGeneric {
		shared = boundedSharedCorporaPointer(sharedCorporaPointerFor(cfg), charBudget/2)
	}
	sharedBytes := 0
	if shared != nil {
		sharedBytes = jsonLen(map[string]any{"shared_corpora": shared})
	}
	textBudget := maxInt(0, charBudget-sharedBytes)
	text := buildContext(cfg, items, textBudget, query != "")
	resultCount := len(items)
	if intent == contextIntentOpenLoops {
		text = renderOpenCommitmentContext(commitments, textBudget)
		resultCount = len(commitments)
	}
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "context_memory", Query: query, Scope: scope, Results: resultCount, Millis: time.Since(start).Milliseconds()})
	used := estimateTokensUsed(len(text) + sharedBytes)
	// #241: health scoped the same way as mcpSearchMemory's — an excluded
	// source must not drag the always-present health banner down. Reuses the
	// SAME `now` captured once above (briefClock()), not a fresh time.Now().
	health := compactHealthOf(cfg, now)
	if filters.Source != "" {
		health = compactHealthFiltered(cfg, now, filters)
	}
	out := map[string]any{
		"context":     text,
		"freshness":   sourceFreshness(cfg),
		"budget_unit": budgetUnitTokens,
		"budget":      tokenBudget,
		"used":        used,
		"health":      health,
	}
	if r := filters.Receipt(); r != nil {
		out["filters"] = r
	}
	// #241 acceptance: explicit excluded_by_filter marker — see
	// mcpSearchMemory's identical block for the full rationale.
	if filters.Source != "" {
		if excl := excludedByFilterSources(cfg, now, filters); len(excl) > 0 {
			out["excluded_by_filter"] = excl
		}
	}
	// Only the generic query path reads subscribed shares. Every other path
	// (no query, current state, open loops) points at them instead, so a
	// machine that only subscribes never reads as empty. Absent with no
	// subscriptions.
	if shared != nil {
		out["shared_corpora"] = shared
	}
	// Issue #237, round-3 amendment: an OPTIONAL top-level "corroborating" array,
	// a sibling of "context" — the SAME compact four-key ref shape search_memory
	// and think use, collecting every cluster head's folded members across
	// `items`. Present ONLY when clustering actually folded a member (not an
	// always-there-possibly-empty key), so a zero-cluster query stays byte-
	// identical to pre-#237 output — no "corroborating" key anywhere.
	var corroborating []CorroboratingRef
	for _, m := range items {
		corroborating = append(corroborating, m.Corroborating...)
	}
	if len(corroborating) > 0 {
		out["corroborating"] = corroborating
	}
	if intent != contextIntentOpenLoops {
		out["evidence_manifest"] = evidenceManifest(items, items)
	}
	recordMCPPhases(ctx, retrieval, time.Since(assemblyStarted))
	return out, nil
}

func mcpThink(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	query := strArg(args, "query", "")
	res, err := buildThink(ctx, cfg, query, strArg(args, "scope", ""), intArg(args, "limit", 8), time.Now())
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "think", Query: query, Scope: strArg(args, "scope", ""), Results: len(res.Evidence), Millis: time.Since(start).Milliseconds()})
	out := map[string]any{"think": res, "health": compactHealthOf(cfg, time.Now())}
	// Issue #238: opt-in confidence envelope (see mcpSearchMemory's identical
	// gate). Skipped on error so a failed buildThink never fabricates a
	// confidence reading over an incomplete/zero-value result.
	if err == nil && boolArg(args, "confidence", false) {
		out["confidence"] = thinkConfidence(res, cfg, time.Now())
	}
	return out, err
}

func mcpListEntities(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	ents, err := entitiesForMCP(ctx, cfg, strArg(args, "kind", ""), intArg(args, "limit", mcpListEntitiesDefaultLimit))
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "list_entities", Results: len(ents), Millis: time.Since(start).Milliseconds()})
	return map[string]any{"entities": ents, "health": compactHealthOf(cfg, time.Now())}, err
}

func mcpGetEntity(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	res, err := entityDossierForMCP(ctx, cfg, strArg(args, "name", ""), intArg(args, "max_tokens", 0))
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "get_entity", Query: strArg(args, "name", ""), Millis: time.Since(start).Milliseconds()})
	return map[string]any{"entity": res, "health": compactHealthOf(cfg, time.Now())}, err
}

func mcpDigest(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	// MCP digest is preview by construction (no advance arg exists — D-02). An
	// explicit since_hours selects the plain-window path (SC#2); 0 => DELTA mode.
	//
	// D-05 knob-alive: we surface a GENEROUS per-source cap (mcpDigestMaxItems)
	// so the byte BUDGET — not the human-brief cap (digestDefaultCap=8) — is the
	// real limiter. That is what makes max_tokens actually scale the content: a
	// 20k request can surface more items than the 6k default. The MCP path is
	// always preview (advance=false), so raising the cap has no watermark effect
	// (no snapshot is written, no items are marked-read).
	opts := briefOpts{
		sinceHours:   intArg(args, "since_hours", 0),
		perSourceCap: mcpDigestMaxItems,
		source:       strArg(args, "source", ""),
		scope:        strArg(args, "scope", ""),
		sinceDays:    clampSinceDays(intArg(args, "since_days", 0)),
	}
	if name := strArg(args, "entity", ""); name != "" {
		idSet, rerr := resolveEntityFilter(ctx, cfg, name)
		if rerr != nil {
			return nil, rerr
		}
		opts.entityIDSet = idSet
	}
	// Read the clock through the briefClock seam (defaults to time.Now in
	// production) so the digest tool is clock-pinnable in tests, like the brief
	// tool — keeps the SC#4 byte-identical gate deterministic instead of
	// straddling a one-second boundary between two generations.
	d, derr := buildDigest(cfg, briefClock(), opts)
	if derr != nil {
		return nil, derr
	}
	// Ship ONE budgeted payload — the typed-delta sections + the derived
	// source_states, scaled by max_tokens (default ~6k, max 20k). NO `digest`
	// render string beside the sections (that doubling — clipped render PLUS the
	// full unclipped sections — is the bug we fix here). The CLI keeps the render
	// path (renderDigest); the agent reads the structured payload directly.
	budgetChars := mcpDigestBudgetChars(cfg, intArg(args, "max_tokens", 0))
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "digest", Results: len(d.Sections), Millis: time.Since(start).Milliseconds()})
	// Opt-in envelope (15-02, D15-3): when `envelope` is true, return the
	// DigestEnvelope — the SAME budgeted base payload PLUS a synthesis_prompt
	// built from those budgeted sections (model-free: Mora attaches a STRING the
	// agent runs, NO sampling/model call — SC#2). When false/absent (the safe
	// default), return the EXACT digestMCPPayload map as today: byte-identical,
	// no synthesis_prompt key, so the T0 gate + the plain digest tests are
	// unregressed (T-15-04).
	if boolArg(args, "envelope", false) {
		return budgetEnvelopePayload(cfg, d, budgetChars), nil
	}
	return digestMCPPayload(cfg, d, budgetChars), nil
}

func mcpBrief(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	// The single tool call an MCP agent makes at session start (D16-3/SC#2). It
	// returns the SAME ONE budgeted payload as `digest`, resolved to the freshest
	// brief: briefDigest builds the DELTA preview and falls back to the fixed 24h
	// window when the delta is empty (the resolveBrief generate semantics) so an
	// agent ALWAYS gets context. LOCAL + read-only by construction — briefDigest
	// forces advance:false on every build, so the tool NEVER syncs and NEVER
	// advances the Phase-12 watermark (D16-2/SC#4, zero egress). The verbatim-file
	// path is the human CLI's; the agent reads the STRUCTURED, budgeted projection
	// (like the digest tool), not a render string.
	if dir := strArg(args, "project_dir", ""); dir != "" {
		if mcpWorkspaceManaged(ctx) {
			return nil, errMCPWorkspaceUnavailable
		}
		return projectBriefForDir(cfg, dir, strings.TrimPrefix(agentCallerFrom(ctx), "mcp-stdio/"), briefClock())
	}
	// Managed project sessions never fall through to a vault-wide daily digest.
	// A legacy explicit --project-dir server retains its administrator behavior.
	if mcpWorkspaceManaged(ctx) && boolArg(args, "daily", false) {
		return nil, errMCPWorkspaceUnavailable
	}
	// A server started with --project-dir for a bound folder answers a bare
	// brief with that project's rules; daily:true asks for the daily brief.
	if p, ok := mcpProjectFrom(ctx); ok && !boolArg(args, "daily", false) {
		if mcpWorkspaceManaged(ctx) {
			filter, ferr := mcpProjectFilter(ctx, "", searchFilters{})
			if ferr != nil {
				return nil, ferr
			}
			text, ids, err := buildProjectBriefFiltered(cfg, p.scope, p.root, strings.TrimPrefix(agentCallerFrom(ctx), "mcp-stdio/"), briefClock(), filter)
			return projectBriefResult{Scope: p.scope, Root: p.root, Text: text, IDs: ids}, err
		}
		text, ids, err := buildProjectBriefWithin(cfg, p.scope, p.root, strings.TrimPrefix(agentCallerFrom(ctx), "mcp-stdio/"), briefClock(), projectBriefMaxChars)
		return projectBriefResult{Scope: p.scope, Root: p.root, Text: text, IDs: ids}, err
	}
	start := time.Now()
	var err error
	// A filtered brief uses the filter-aware factory (same delta→24h-window
	// fallback as the human resolveBrief); the unfiltered default stays briefDigest
	// so the payload is byte-identical (T0 gate + plain-brief tests unregressed).
	bopts := briefOpts{
		perSourceCap: mcpDigestMaxItems,
		scope:        strArg(args, "scope", ""),
		sinceDays:    clampSinceDays(intArg(args, "since_days", 0)),
	}
	if name := strArg(args, "entity", ""); name != "" {
		idSet, rerr := resolveEntityFilter(ctx, cfg, name)
		if rerr != nil {
			return nil, rerr
		}
		bopts.entityIDSet = idSet
	}
	var d Digest
	if bopts.filtered() {
		d, err = filteredBriefDigest(cfg, briefClock(), bopts)
	} else {
		d, err = briefDigest(cfg, briefClock(), mcpDigestMaxItems)
	}
	if err != nil {
		return nil, err
	}
	budgetChars := mcpDigestBudgetChars(cfg, intArg(args, "max_tokens", 0))
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "brief", Results: len(d.Sections), Millis: time.Since(start).Milliseconds()})
	// The brief is a delta over the user's own connectors and does not
	// summarize subscribed shares. When shares exist it says so and names the
	// tools that read them. The pointer's bytes come out of the item budget so
	// the payload still fits max_tokens. With no subscriptions shared is nil
	// and the payload below is byte-identical to the pre-share one.
	shared := boundedSharedCorporaPointer(sharedCorporaPointerFor(cfg), budgetChars/2)
	// The review notice rides outside the item budget's reach: its bytes come
	// out of the budget first, so the payload still fits max_tokens.
	notice := reviewNotice(ctx, cfg)
	if notice != "" {
		budgetChars = maxInt(0, budgetChars-jsonLen(map[string]any{"review_notice": notice}))
	}
	withNotice := func(payload map[string]any) map[string]any {
		if notice != "" {
			payload["review_notice"] = notice
		}
		return payload
	}
	// Reuse the Phase-15 budget machinery VERBATIM (additive — the digest case and
	// its helpers are untouched): envelope-gated synthesis_prompt, max_tokens
	// budget, T0-safe by construction (16-03 adds the gate row). Model-free: the
	// synthesis_prompt is a STRING the agent runs with its own model — no sampling.
	if shared == nil {
		if boolArg(args, "envelope", false) {
			env := budgetEnvelopePayload(cfg, d, budgetChars)
			env.ReviewNotice = notice
			return env, nil
		}
		return withNotice(digestMCPPayload(cfg, d, budgetChars)), nil
	}
	budgetChars = maxInt(0, budgetChars-jsonLen(map[string]any{"shared_corpora": shared}))
	if boolArg(args, "envelope", false) {
		env := budgetEnvelopePayload(cfg, d, budgetChars)
		env.SharedCorpora = shared
		env.ReviewNotice = notice
		return env, nil
	}
	payload := digestMCPPayloadAtBudget(cfg, d, budgetChars)
	payload["shared_corpora"] = shared
	return withNotice(payload), nil
}

func mcpMeetingPrep(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	start := time.Now()
	eventID := strArg(args, "event_id", "")
	name := strArg(args, "name", "")
	if eventID != "" && name != "" {
		return nil, errors.New("meeting_prep event_id cannot be combined with name")
	}
	at := prepClock()
	if raw := strArg(args, "at", ""); raw != "" {
		parsed, perr := time.Parse(time.RFC3339, raw)
		if perr != nil {
			return nil, fmt.Errorf("invalid at %q (want RFC3339): %w", raw, perr)
		}
		at = parsed
	}
	var filter map[string]bool
	if name != "" {
		idSet, rerr := resolveEntityFilter(ctx, cfg, name)
		if rerr != nil {
			return nil, rerr
		}
		filter = idSet
	}
	var brief MeetingBrief
	var err error
	if eventID != "" {
		brief, err = buildEventMeetingBrief(
			ctx, cfg, eventID, at,
			intArg(args, "max_tokens", 0),
			intArg(args, "limit", meetingBriefDefaultPerGuest),
		)
	} else {
		brief, err = buildNextMeetingBrief(
			ctx, cfg, at, filter,
			intArg(args, "max_tokens", 0),
			intArg(args, "limit", meetingBriefDefaultPerGuest),
		)
	}
	if err != nil {
		return nil, humanizeIndexBusy(err)
	}
	if verr := brief.Validate(); verr != nil {
		return nil, fmt.Errorf("refusing uncited meeting_prep payload: %w", verr)
	}
	recordMCPUsage(ctx, cfg, usageEvent{Tool: "meeting_prep", Results: meetingBriefLineCount(brief), Millis: time.Since(start).Milliseconds()})
	return brief, nil
}

func mcpDeleteMemory(ctx context.Context, cfg Config, args map[string]any) (any, error) {
	id := strArg(args, "id", "")
	m, err := findMemory(cfg, id)
	if err != nil {
		return nil, err
	}
	if err := refuseConnectorDelete(m); err != nil {
		return nil, err
	}
	// The shared core holds the same saved-memory guard as CLI delete, undo,
	// and desktop review, keeping the checked revision and mutation atomic.
	reconcile, err := deleteMemoryFile(ctx, cfg, m)
	if err != nil {
		return nil, err
	}
	if reconcile {
		scheduleAuthoredReconciliation(cfg)
	}
	return map[string]any{"deleted": id, "health": compactHealthOf(cfg, time.Now())}, nil
}

// mcpParam describes one tool argument for the JSON Schema published in
// tools/list. Agents (Codex, Claude Code) read this to learn exactly what to
// pass — without it the tools sit unused (the pilot's "commands aren't useful
// directly" report).
type mcpParam = mcppkg.Param

// mcpTool builds a tools/list entry with a precise inputSchema. additionalProperties
// is false so strict clients (Codex) know the arg set is closed; tools with no
// params still publish an explicit empty object schema rather than the old
// catch-all that gave agents zero guidance.

// boolArg reads an MCP tool arg as a bool. MCP arguments arrive as map[string]any
// from json.Unmarshal, so we accept a native JSON bool directly and ALSO a
// "true"/"false" string from a lenient client; anything else (absent, a number, a
// malformed string) falls back to def. This mirrors strArg/intArg's defensive
// type-switch — an untrusted/absent value never crashes and never silently flips
// the safe default (the opt-in envelope arg must default OFF, 15-02 T-15-04).
