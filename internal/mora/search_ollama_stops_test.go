package mora

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Ollama passes the availability check and then stops before it embeds the
// query. The search must lose only the vector arm, never the keyword hit.
func TestSearchKeepsKeywordHitsWhenOllamaStopsMidSearch(t *testing.T) {
	var probeDown, embedDown atomic.Bool
	var failedEmbeds atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		if probeDown.Load() {
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{map[string]string{"name": "nomic-embed-text", "digest": "one"}}})
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		if embedDown.Load() {
			failedEmbeds.Add(1)
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float64{1, 0, 0, 0}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	withTempHome(t)
	run(t, "init")
	run(t, "write", "--scope", "global", "--title", "Needle", "--text", "needle evidence")
	run(t, "index", "rebuild")
	cfg := mustConfig(t)

	search := func(t *testing.T) {
		t.Helper()
		got, err := defaultSearchForMCPFiltered(testCtx(t), cfg, "needle", "", 5)
		if err != nil {
			t.Fatalf("search failed: %v", err)
		}
		if len(got.Results) != 1 || got.Results[0].Title != "Needle" {
			t.Fatalf("results = %+v, want the keyword hit %q", got.Results, "Needle")
		}
	}

	embedDown.Store(true)
	t.Run("stops after the availability check", func(t *testing.T) {
		search(t)
		if failedEmbeds.Load() == 0 {
			t.Fatal("search never reached the failing embed call")
		}
	})

	probeDown.Store(true)
	t.Run("down before the search", search)
}
