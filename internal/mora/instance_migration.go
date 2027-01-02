package mora

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	ingestpkg "github.com/pyranthus-hq/mora/internal/ingest"
	"github.com/pyranthus-hq/mora/internal/memory"
	memfile "github.com/pyranthus-hq/mora/internal/memoryfile"
)

// Issue #495 — the per-instance naming boundary. Connector writes for a
// labeled account stamp the account onto the StableID ("gmail_thread/t1@work",
// see the ingestGoogle write callback), which files the memory under an
// instance-suffixed filename. Vaults that predate per-instance identity still
// hold the UNSUFFIXED file for the same provider object, so one sync leaves two
// memory files describing one provider object; both derive identical commitment
// opening refs (provider-identity message refs, internal/google/gmail.go), and
// `mora index rebuild` dies on the commitments UNIQUE constraint.
//
// An unsuffixed file is not always residue. The default account writes the same
// name, so while a default source of that type is connected the two files are
// two live copies, and removing one only makes the next default sync write it
// again.
//
// migrateLegacyInstanceFile is the sync-time migration: called from the single
// connector-write chokepoint (writeMappedMemoryDetailed) AFTER the canonical
// instance-suffixed file is confirmed on disk, it removes the legacy unsuffixed
// twin — but ONLY when every safety gate passes:
//
//  1. The record actually carries an account suffix ("id@account").
//  2. The canonical suffixed file exists on disk (just published, or
//     content-hash unchanged). No canonical file ⇒ nothing supersedes the
//     legacy evidence and nothing is removed.
//  3. The candidate legacy file parses and its frontmatter proves it is the
//     SAME provider object: same base id, same Provider, same non-empty
//     ProviderID, and no account label of its own. Anything else stays put.
//  4. Currency: a strictly NEWER last_synced on the legacy file keeps it (the
//     vault is user evidence; the migration may only retire evidence that the
//     canonical file carries at least as currently).
//  5. The source list names this account's source and no enabled default source
//     of that type. A missing or unreadable list keeps the file.
//  6. The canonical file holds all the legacy file says (holdsAll), so an owner
//     edit or an older version of the item is not lost.
//
// It returns why it kept a file that it could not clear, or "" when nothing is
// left to report. Every failure mode is a no-op, never a sync error:
// migration is best-effort cleanup, and the rebuild-side twin defense
// (insertCommitmentRows) covers any stray pair that survives.
func migrateLegacyInstanceFile(cfg Config, mm memory.MappedMemory) (kept string) {
	baseID, suffixed := splitInstanceSuffix(mm.StableID, mm.Account)
	if !suffixed {
		return "" // default-instance write; nothing to migrate
	}
	canonicalPath := ingestpkg.MappedTargetPath(cfg, mm)
	// Lstat + IsRegular on BOTH sides: a symlinked canonical (or legacy) could
	// otherwise alias the same underlying file, and removing the "legacy" path
	// would destroy the only real copy behind a dangling link.
	if fi, err := os.Lstat(canonicalPath); err != nil || !fi.Mode().IsRegular() {
		return "" // canonical not published as a regular file — never remove evidence without its replacement
	}
	legacyPath := filepath.Join(memfile.SourcesRoot(cfg), mm.Provider,
		memfile.OSSafeBase(memory.SafeFilename(baseID))+".md")
	if legacyPath == canonicalPath {
		return "" // defensive: must be unreachable for a genuinely suffixed id
	}
	if fi, err := os.Lstat(legacyPath); err != nil {
		return "" // no legacy file — the common, already-migrated case
	} else if !fi.Mode().IsRegular() {
		return keptLegacy("not a regular file", legacyPath, nil)
	}
	// The canonical file must itself prove it is the suffixed form of this
	// record before anything is retired on its authority.
	canon, err := parseVaultMemory(cfg, canonicalPath)
	if err != nil || canon.ID != mm.StableID {
		return keptLegacy("the named copy failed the identity check", legacyPath, err)
	}
	parsed, err := parseVaultMemory(cfg, legacyPath)
	if err != nil {
		return keptLegacy("unparseable", legacyPath, err)
	}
	if !isLegacyInstanceTwin(parsed, baseID, mm) {
		// Not provably the same provider object — leave it alone. Two files
		// that are not twins are distinct memories, not duplicates.
		return ""
	}
	sources, err := loadSources(cfg)
	if err != nil {
		return keptLegacy("source list unreadable", legacyPath, err)
	}
	connected := func(account string) bool {
		return slices.ContainsFunc(sources, func(s Source) bool { return s.Type == mm.Provider && s.Account == account })
	}
	if defaultAccountSyncs(sources, mm.Provider) {
		return "" // the default account's live copy
	}
	if !connected(mm.Account) {
		// A missing source list reads as empty, which proves nothing.
		return keptLegacy("the source list does not name this account", legacyPath, nil)
	}
	if legacyInstanceNewer(parsed.LastSynced, mm.LastSynced) {
		return keptLegacy("newer than the named copy", legacyPath, nil)
	}
	if !holdsAll(canon, parsed, mm.Account) {
		return keptLegacy("differs from the named copy", legacyPath, nil)
	}
	if err := os.Remove(legacyPath); err != nil {
		return keptLegacy("remove failed", legacyPath, err)
	}
	fmt.Fprintf(os.Stderr, "migrated legacy source file %s -> %s (same provider object, per-instance naming)\n", legacyPath, filepath.Base(canonicalPath))
	return ""
}

// defaultAccountSyncs reports whether an enabled default-account source of this
// provider is there to write the unsuffixed files.
func defaultAccountSyncs(sources []Source, provider string) bool {
	return slices.ContainsFunc(sources, func(s Source) bool { return s.Type == provider && s.Account == "" && s.IsEnabled() })
}

// splitInstanceSuffix strips the "@<account>" tail a labeled-account connector
// appended to a StableID. ok=false for default-instance ids (no account).
func splitInstanceSuffix(stableID, account string) (base string, ok bool) {
	if account == "" {
		return "", false
	}
	return strings.CutSuffix(stableID, "@"+account)
}

// isLegacyInstanceTwin reports whether parsed is frontmatter-provable evidence
// of the SAME provider object as mm's pre-suffix form.
func isLegacyInstanceTwin(parsed Memory, baseID string, mm memory.MappedMemory) bool {
	return parsed.ID == baseID &&
		parsed.Provider == mm.Provider &&
		mm.ProviderID != "" &&
		parsed.ProviderID == mm.ProviderID &&
		parsed.Account == ""
}

// holdsAll reports whether canon carries everything legacy says. Meta that only
// canon has is fine. The volatile keys that the content hash skips are not part
// of what a file says, and neither is the account in a Gmail message ref.
func holdsAll(canon, legacy Memory, account string) bool {
	if legacy.MetaCorrupt {
		return false // what it says cannot be read
	}
	said := func(m Memory) map[string]any {
		refs := memory.MappedMemory{Provider: legacy.Provider, StableID: legacy.ID, Meta: maps.Clone(m.Meta)}
		canonicalizeGmailMappedRefs(&refs, account)
		return memory.ContentMeta(refs.Meta)
	}
	want, got := said(legacy), said(canon)
	for key := range want {
		a, errA := json.Marshal(want[key])
		b, errB := json.Marshal(got[key])
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			return false
		}
	}
	return legacy.Title == canon.Title && legacy.Text == canon.Text && legacy.Type == canon.Type &&
		legacy.Scope == canon.Scope && slices.Equal(legacy.Tags, canon.Tags) && legacy.Truncated == canon.Truncated &&
		legacy.CreatedAt == canon.CreatedAt && legacy.DeletedAt == canon.DeletedAt &&
		reflect.DeepEqual(legacy.Decision, canon.Decision)
}

// legacyInstanceNewer reports whether the legacy file's last_synced parses on
// BOTH sides and is strictly after the incoming record's. Unparseable or empty
// stamps never block migration: the incoming record is fresh connector output
// by construction.
func legacyInstanceNewer(legacySynced, incomingSynced string) bool {
	tLegacy, errLegacy := time.Parse(time.RFC3339, legacySynced)
	tIncoming, errIncoming := time.Parse(time.RFC3339, incomingSynced)
	return errLegacy == nil && errIncoming == nil && tLegacy.After(tIncoming)
}

func keptLegacy(why, legacyPath string, err error) string {
	if err != nil {
		return fmt.Sprintf("%s (%s: %v)", legacyPath, why, err)
	}
	return fmt.Sprintf("%s (%s)", legacyPath, why)
}
