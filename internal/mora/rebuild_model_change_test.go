package mora

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// One rebuild must never store vectors from two model versions under one digest.
// The fake daemon encodes the version that produced a vector in the vector itself,
// so each stored row can be checked against the digest it is stamped with.
func TestRebuildNeverMixesModelVersionsUnderOneDigest(t *testing.T) {
	const memories = 4
	versionVec := map[string][]float64{"old": {1, 0}, "new": {0, 1}}

	for _, tc := range []struct {
		name string
		// serves gives the version in use from the n-th embed call (1-based) on.
		serves func(call int) string
		// swapAfterLookup changes the model right after the rebuild's first digest
		// lookup, before any embed.
		swapAfterLookup bool
		// wantEmbeds is how many embed calls the rebuild makes before it stops.
		wantEmbeds int
	}{
		{"before the first embed", func(int) string { return "new" }, true, 0},
		{"mid rebuild", func(n int) string {
			if n > 2 {
				return "new"
			}
			return "old"
		}, false, 3},
		{"at the last embed", func(n int) string {
			if n >= memories {
				return "new"
			}
			return "old"
		}, false, memories},
		{"changed and restored mid rebuild", func(n int) string {
			if n == 2 {
				return "new"
			}
			return "old"
		}, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			version, calls, armed := "old", 0, false
			mux := http.NewServeMux()
			mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{"name": "nomic-embed-text:latest", "digest": version}}})
				if armed && tc.swapAfterLookup {
					version = "new"
				}
			})
			mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if armed {
					calls++
					version = tc.serves(calls)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"embedding": versionVec[version]})
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)
			t.Setenv("MORA_EMBEDDER", "ollama")
			t.Setenv("MORA_OLLAMA_URL", srv.URL)
			t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
			withTempHome(t)
			run(t, "init")
			for _, title := range []string{"cat", "boat", "tree", "lamp"} {
				run(t, "write", "--scope", "global", "--title", title, "--text", title+" note")
			}
			cfg := mustConfig(t)
			if _, err := rebuildIndex(testCtx(t), cfg); err != nil {
				t.Fatalf("clean rebuild: %v", err)
			}

			// checkRows fails on any row whose vector did not come from its digest,
			// and returns the one digest that all rows carry.
			checkRows := func(when string) string {
				t.Helper()
				db, err := sql.Open("sqlite", roIndexDSN(cfg))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				rows, err := db.Query(`SELECT m.title, v.model, v.vec FROM mem_vectors v JOIN memories m ON m.id = v.memory_id ORDER BY m.title`)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				n := 0
				digests := map[string]bool{}
				for rows.Next() {
					var title, model string
					var blob []byte
					if err := rows.Scan(&title, &model, &blob); err != nil {
						t.Fatal(err)
					}
					n++
					_, digest, _ := strings.Cut(model, "@")
					digests[digest] = true
					producer := "old"
					if decodeVec(blob)[0] == 0 {
						producer = "new"
					}
					if producer != digest {
						t.Errorf("%s: row %q is stamped with digest %q but model version %q produced its vector", when, title, digest, producer)
					}
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				if n != memories || len(digests) != 1 {
					t.Errorf("%s: %d rows under digests %v, want %d rows under one digest", when, n, digests, memories)
				}
				for d := range digests {
					return d
				}
				return ""
			}
			checkRows("clean index")

			mu.Lock()
			armed = true
			mu.Unlock()
			_, err := rebuildIndex(testCtx(t), cfg)
			if got := checkRows("after the model changed during a rebuild"); got != "old" {
				t.Errorf("the previous index was not kept: rows carry digest %q", got)
			}
			if !errors.Is(err, errModelChangedDuringRebuild) {
				t.Errorf("rebuild error = %v, want errModelChangedDuringRebuild", err)
			}
			mu.Lock()
			embeds := calls
			mu.Unlock()
			if embeds != tc.wantEmbeds {
				t.Errorf("rebuild made %d embed calls, want %d", embeds, tc.wantEmbeds)
			}

			// The next rebuild, with the model settled, succeeds under its digest.
			mu.Lock()
			armed, version = false, "new"
			mu.Unlock()
			if _, err := rebuildIndex(testCtx(t), cfg); err != nil {
				t.Fatalf("rebuild after the change: %v", err)
			}
			if got := checkRows("after the next rebuild"); got != "new" {
				t.Errorf("the next rebuild stamped digest %q, want %q", got, "new")
			}
		})
	}
}
