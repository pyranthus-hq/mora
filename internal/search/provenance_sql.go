package search

import (
	"database/sql/driver"

	"github.com/pyranthus-hq/mora/internal/genericutil"
	"github.com/pyranthus-hq/mora/internal/memory"
	"modernc.org/sqlite"
)

// Provenance must be applied inside SQL, before ORDER BY and LIMIT, or rows the
// caller may not read crowd out rows it may. These fragments call the Go
// derivation instead of restating its path and id rules in SQL, so the two
// cannot drift apart. Both expect the memories table under the alias m, and both
// take one bound argument: the root of the vault the index describes
// (Filter.VaultDir), or "" when it is not known.
const (
	// ProvenanceSQL is memory.DeriveProvenance over an indexed row.
	ProvenanceSQL = "mora_provenance(m.id, m.path, m.tags, m.provider, m.scope, ?)"
	// authoredOnlySQL is AuthoredOnlyAllows over an indexed row.
	authoredOnlySQL = "mora_authored_only(m.id, m.path, m.tags, m.provider, m.scope, ?)"
)

// AuthoredOnlyAllows reports whether an AuthoredOnly filter keeps the record:
// an agent wrote it, and it carries no provider unless it is a mirror of an
// agent's own notes.
func AuthoredOnlyAllows(m memory.Memory) bool {
	return memory.DeriveProvenance(m) == memory.ProvenanceAuthored && (m.Provider == "" || memory.IsAgentNoteMirror(m))
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("mora_provenance", 6, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return memory.DeriveProvenance(indexedMemory(args)), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("mora_authored_only", 6, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if AuthoredOnlyAllows(indexedMemory(args)) {
			return int64(1), nil
		}
		return int64(0), nil
	})
}

// indexedMemory rebuilds the fields provenance reads from the id, path, tags,
// provider and scope columns and the vault root. A NULL column reads as empty.
func indexedMemory(args []driver.Value) memory.Memory {
	text := func(i int) string {
		switch v := args[i].(type) {
		case string:
			return v
		case []byte:
			return string(v)
		}
		return ""
	}
	return memory.Memory{ID: text(0), Path: text(1), Tags: genericutil.SplitCSV(text(2)), Provider: text(3), Scope: text(4), VaultDir: text(5)}
}
