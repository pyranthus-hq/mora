package mora

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
)

// A search that finds no index file rebuilds it, and the rebuild probes Ollama
// again after the router did. The vector query must use the embedder the rebuild
// indexed with: the router's older digest matches no stored row (#617).
func TestHybridSearchMissingIndexUsesRebuildEmbedder(t *testing.T) {
	const memories = 3
	// setup returns a vault with no index file, plus the /api/tags probe counter.
	// Probe 1 (the router's) sees digest "old"; later probes see "new", or a
	// failing daemon when down is true.
	setup := func(t *testing.T, down bool) (Config, *atomic.Int32) {
		t.Helper()
		var probes atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
			digest := "old"
			if probes.Add(1) > 1 {
				if down {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				digest = "new"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{"name": "nomic-embed-text", "digest": digest}}})
		})
		mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float64{1, 0, 0, 0}})
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		t.Setenv("MORA_EMBEDDER", "ollama")
		t.Setenv("MORA_OLLAMA_URL", srv.URL)
		t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
		withTempHome(t)
		run(t, "init")
		cfg := mustConfig(t)
		for i := 0; i < memories; i++ {
			if err := writeMemory(cfg, Memory{ID: fmt.Sprintf("memory-%d", i), Scope: "global", Type: "note", Title: "needle", Text: "needle evidence", CreatedAt: "2026-10-01T00:00:00Z"}); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Remove(dbPath(cfg)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		probes.Store(0)
		return cfg, &probes
	}

	t.Run("digest changes", func(t *testing.T) {
		cfg, probes := setup(t, false)
		// Search 1 probes for the router and the rebuild, and the rebuild's model
		// guard adds one probe before the first embed, one after each, and one under
		// the writer lock before it signs the vectors made ahead of it. Search 2
		// finds the index and must add only the router's probe.
		const first = 2 + 1 + memories + 1
		for i, wantProbes := range []int32{first, first + 1} {
			got, err := defaultSearchForMCPFiltered(testCtx(t), cfg, "needle", "", 5)
			if err != nil {
				t.Fatalf("search %d: %v", i+1, err)
			}
			if len(got.Trace.Vec) != memories {
				t.Errorf("search %d: vector arm returned %d rows, want %d", i+1, len(got.Trace.Vec), memories)
			}
			if n := probes.Load(); n != wantProbes {
				t.Errorf("search %d: %d Ollama probes so far, want %d", i+1, n, wantProbes)
			}
		}
	})

	t.Run("daemon goes down", func(t *testing.T) {
		cfg, _ := setup(t, true)
		got, err := defaultSearchForMCPFiltered(testCtx(t), cfg, "needle", "", 5)
		if !errors.Is(err, errEmbedderUnavailable) {
			t.Fatalf("got err=%v with %d results, want errEmbedderUnavailable", err, len(got.Results))
		}
	})
}
