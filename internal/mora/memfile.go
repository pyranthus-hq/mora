package mora

import (
	"encoding/hex"
	"fmt"
	"github.com/pyranthus-hq/mora/internal/atomicio"
	"github.com/pyranthus-hq/mora/internal/memory"
	memfile "github.com/pyranthus-hq/mora/internal/memoryfile"
	"io/fs"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func renderMemory(m Memory) ([]byte, error) {
	normalized := m
	normalized.Decision = normalizeDecisionValidity(m)
	return memfile.Render(normalized)
}
func parseMemory(path string) (Memory, error) {
	d, err := memfile.Parse(path)
	if err != nil {
		return Memory{}, err
	}
	m := d
	if m.Type == "decision" {
		m.Decision = normalizeDecisionValidity(m)
	}
	return m, nil
}
func parseMemoryBytes(path string, b []byte) (Memory, error) {
	d, err := memfile.ParseBytes(path, b)
	if err != nil {
		return Memory{}, err
	}
	m := d
	if m.Type == "decision" {
		m.Decision = normalizeDecisionValidity(m)
	}
	return m, nil
}

// parseVaultMemory and parseVaultMemoryBytes read a record that lives in cfg's
// own vault. They record the vault root, which provenance needs; use the plain
// forms only for files outside the vault, such as a subscribed share's corpus.
func parseVaultMemory(cfg Config, path string) (Memory, error) {
	m, err := parseMemory(path)
	return inVault(cfg, m), err
}
func parseVaultMemoryBytes(cfg Config, path string, b []byte) (Memory, error) {
	m, err := parseMemoryBytes(path, b)
	return inVault(cfg, m), err
}

// vaultReader is parseVaultMemory for callers that take a path-only reader.
func vaultReader(cfg Config) func(string) (Memory, error) {
	return func(path string) (Memory, error) { return parseVaultMemory(cfg, path) }
}
func inVault(cfg Config, m Memory) Memory {
	m.VaultDir = cfg.VaultDir
	return m
}
func memoriesRoot(cfg Config) string                  { return memfile.MemoriesRoot(cfg) }
func sourcesRoot(cfg Config) string                   { return memfile.SourcesRoot(cfg) }
func memoryPath(cfg Config, m Memory) (string, error) { return memfile.Path(cfg, m) }
func osSafeBase(id string) string                     { return memfile.OSSafeBase(id) }
func allMemoryFiles(cfg Config) ([]string, error)     { return memfile.All(cfg) }

// writeMemory renders m and atomicWrites it to its memoryPath at the memory's
// EXISTING id. It is the non-exclusive writer: it overwrites (last-writer-wins),
// so it is NOT used for brand-new user memories — those go through createMemory,
// which is collision-proof against a freshly minted, non-deterministic id. Its
// remaining role is writing a memory at a known, caller-supplied id (test seeding,
// and any caller that already owns the id); connector memories use writeMappedMemory.
func writeMemory(cfg Config, m Memory) error {
	body, err := renderMemory(m)
	if err != nil {
		return err
	}
	path, err := memoryPath(cfg, m)
	if err != nil {
		return err
	}
	return atomicio.Write(path, body, 0o644)
}
func findMemoryRaw(cfg Config, id string) (Memory, error) {
	return findMemoryRawWithReader(cfg, id, vaultReader(cfg))
}

func findMemoryRawWithReader(cfg Config, id string, read func(string) (Memory, error)) (Memory, error) {
	files, err := allMemoryFiles(cfg)
	if err != nil {
		return Memory{}, err
	}
	return findMemoryInFiles(files, id, read)
}

// findMemoryInFiles is the lookup over a file list the caller already has, so a
// caller with many ids lists the vault once.
func findMemoryInFiles(files []string, id string, read func(string) (Memory, error)) (Memory, error) {
	// Google memories store an ID like "gmail_thread/abc" but are filed under the
	// SafeFilename form "gmail_thread_abc.md", so match both shapes. On Windows
	// the on-disk name is the osSafeBase form (reserved chars mapped + a hash
	// suffix), which matches neither, so add those shapes too; on macOS/Linux
	// osSafeBase is the identity, so osBase/osSafe collapse onto base/safeBase.
	base := id + ".md"
	safeBase := memory.SafeFilename(id) + ".md"
	osBase := osSafeBase(id) + ".md"
	osSafe := osSafeBase(memory.SafeFilename(id)) + ".md"
	// Keep the common provider/write-minted shapes fast, but never make the file
	// name part of memory identity. Imported/materialized vaults may use an
	// arbitrary human filename while frontmatter carries the stable id returned by
	// list/search/graph. Defer those files to a second source-of-truth pass.
	var fallback []string
	for _, path := range files {
		b := filepath.Base(path)
		if b != base && b != safeBase && b != osBase && b != osSafe && !strings.Contains(b, id) {
			fallback = append(fallback, path)
			continue
		}
		m, err := read(path)
		if err == nil && m.ID == id {
			return m, nil
		}
	}
	for _, path := range fallback {
		m, err := read(path)
		if err == nil && m.ID == id {
			return m, nil
		}
	}
	return Memory{}, fmt.Errorf("memory not found: %s", id)
}

func findMemory(cfg Config, id string) (Memory, error) {
	m, err := findMemoryRaw(cfg, id)
	if err != nil {
		return Memory{}, err
	}
	if err := requireCurrentMemory(cfg, m.ID); err != nil {
		return Memory{}, err
	}
	return decorateDecision(m, time.Now()), nil
}

func requireCurrentMemory(cfg Config, id string) error {
	g, err := loadGovernance(cfg)
	if err != nil {
		return err
	}
	if !g.memoryVisible(id) {
		return fmt.Errorf("memory is not current: %s (use `mora teach history --memory-id %s` to audit revisions)", id, id)
	}
	return nil
}

// listMemories backs `mora list`, list_memory, and context_memory's no-query
// "recency briefing" fallback. filters is an optional trailing #241
// source/since_hours pair (zero value — a no-op — when omitted, so every
// pre-#241 call site keeps compiling and behaving unchanged). No pre-rank
// subtlety is needed here: every file is already parsed and predicate-checked
// BEFORE the newest-first sort + limit truncate below, so adding the filter
// predicate alongside the existing scope check can never let a filtered-out
// memory crowd out a matching one.
func listMemories(cfg Config, scope string, limit int, filters ...searchFilters) ([]Memory, error) {
	f, err := prepareDispositionFilter(cfg, oneFilter(filters))
	if err != nil {
		return nil, err
	}
	files, err := allMemoryFiles(cfg)
	if err != nil {
		return nil, err
	}
	var out []Memory
	g, err := loadGovernance(cfg)
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		m, err := parseVaultMemory(cfg, path)
		if err != nil {
			continue
		}
		// Skip tombstones (connector deleted_at): listMemories backs the browse /
		// session-start surfaces (`mora list`, list_memory, the no-query
		// context_memory fallback), so a deleted item must not resurface there as a
		// "recent memory". Mirrors the search-index + graph/digest/salience skip.
		// findMemory (explicit by-id read) intentionally still resolves tombstones.
		if m.DeletedAt != "" {
			continue
		}
		if !g.memoryVisible(m.ID) {
			continue
		}
		if scope != "" && m.Scope != scope {
			continue
		}
		if len(f.Scopes) > 0 && !scopeInFilter(f.Scopes, m.Scope) {
			continue
		}
		if f.Active() && !searchFilterPasses(f, m) {
			continue
		}
		out = append(out, decorateDecision(m, time.Now()))
	}
	// Recency here is MEMORY-WRITE recency, not event time (#218). Sorting by
	// created_at ranked a connector memory by its provider occurrence instant, so a
	// calendar event months out led "the most recent memories" while everything
	// Mora had just ingested sank. byIngestRecency (`recency.go`) orders by the
	// per-memory write clock instead and is a total, deterministic order.
	sort.Slice(out, func(i, j int) bool { return byIngestRecency(out[i], out[j]) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func scopeInFilter(scopes []string, scope string) bool {
	for _, allowed := range scopes {
		if allowed == scope {
			return true
		}
	}
	return false
}

// writeWikiIndex refreshes a derived state-cache page. It intentionally never
// writes vault/index.md: every Markdown file in the vault is user/source data.
func writeWikiIndex(cfg Config, count int, updated string) error {
	var sections []string
	for _, dir := range []string{"memories", "sources", "meetings"} {
		root := filepath.Join(cfg.VaultDir, dir)
		var n int
		_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && filepath.Ext(path) == ".md" {
				n++
			}
			return nil
		})
		sections = append(sections, fmt.Sprintf("- %s: %d pages", dir, n))
	}
	body := fmt.Sprintf("# Mora Index\n\n> Generated by `mora index rebuild`.\n> Updated: %s\n> Indexed memories: %d\n\n%s\n", updated, count, strings.Join(sections, "\n"))
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	return atomicio.Write(filepath.Join(cfg.StateDir, "index.md"), []byte(body), 0o644)
}

func newID() string {
	var b [4]byte
	if _, err := randRead(b[:]); err != nil {
		// crypto/rand essentially never fails; if the OS CSPRNG is unavailable,
		// derive the suffix from the PRNG (math/rand/v2, auto-seeded at startup,
		// independent of the OS entropy source) rather than leaving b all-zero.
		// An all-zero suffix would collide on every mint within the same second
		// AND stall createMemory's re-mint retry (identical id each attempt).
		// Memory ids are uniqueness tokens, not secrets, so PRNG entropy suffices.
		// Surface it — never silently degrade — but never fail the write.
		warnRandFallback()
		n := mrand.Uint32()
		b[0], b[1], b[2], b[3] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
	}
	return "mem_" + time.Now().Format("20060102_150405") + "_" + hex.EncodeToString(b[:])
}
func ContentHash(s string) string {
	// FNV-like small stable hash without another dependency.
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return strconv.FormatUint(h, 16)
}
