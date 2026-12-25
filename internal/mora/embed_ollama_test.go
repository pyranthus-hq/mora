package mora

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// cutTagsDaemon is a fake Ollama daemon whose /api/tags reply drops mid-body while cut
// is set. Embeddings always work, so only the digest lookup is broken.
func cutTagsDaemon(t *testing.T) (cut *atomic.Bool) {
	t.Helper()
	const tags = `{"models":[{"name":"nomic-embed-text:latest","digest":"sha256:deadbeef"}]}`
	cut = new(atomic.Bool)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		if cut.Load() {
			w.Header().Set("Content-Length", "500")
			_, _ = w.Write([]byte(tags[:20]))
			return
		}
		_, _ = w.Write([]byte(tags))
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float64{0.6, 0.8}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	return cut
}

// TestRebuildRefusesCutOffTagsReply: a rebuild that read half of /api/tags used to exit
// 0 and store vectors under the bare model id. Searches after the daemon recovered then
// looked for the digest-stamped id and got zero vector hits with no warning.
func TestRebuildRefusesCutOffTagsReply(t *testing.T) {
	t.Setenv("MORA_EMBEDDER", "")
	withTempHome(t)
	run(t, "init")
	cfg := mustConfig(t)
	run(t, "write", "--scope", "global", "--title", "Harbor", "--text", "the ferry leaves at noon")
	run(t, "index", "rebuild")
	before := embVectors(t, cfg)

	// The query shares no word with the memory, so only the vector arm can find it.
	vectorHits := func() int {
		t.Helper()
		got, err := defaultSearchForMCPFiltered(testCtx(t), cfg, "boat schedule", "", 5)
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		if !got.SemanticPath {
			t.Fatal("a recovered daemon must route search to the semantic path")
		}
		return len(got.Trace.Vec)
	}

	cut := cutTagsDaemon(t)
	cut.Store(true)
	out, err := runErr(t, "index", "rebuild")
	if err == nil {
		cut.Store(false)
		t.Fatalf("rebuild accepted a cut-off /api/tags reply: stored model %q, then search got %d vector hits; output:\n%s",
			indexRecordedEmbedder(cfg), vectorHits(), out)
	}
	if !errors.Is(err, errEmbedderUnavailable) {
		t.Fatalf("rebuild error must wrap errEmbedderUnavailable, got %v", err)
	}
	if !embVectorsEqual(before, embVectors(t, cfg)) {
		t.Fatal("a refused rebuild must leave the previous vectors untouched")
	}

	cut.Store(false)
	run(t, "index", "rebuild")
	if got, want := indexRecordedEmbedder(cfg), "ollama:nomic-embed-text@sha256:deadbeef"; got != want {
		t.Fatalf("recorded embedder = %q, want %q", got, want)
	}
	if n := vectorHits(); n != 1 {
		t.Fatalf("vector hits after recovery = %d, want 1", n)
	}
	if out := run(t, "search", "boat schedule"); !strings.Contains(out, "Harbor") {
		t.Fatalf("mora search must find the memory through its vector:\n%s", out)
	}
}

// TestSearchCutOffTagsReplyDegradesToKeyword: when the reply is cut off at query time,
// search must leave the semantic path and answer by keyword. It must not query the
// digest-stamped index with the bare model id.
func TestSearchCutOffTagsReplyDegradesToKeyword(t *testing.T) {
	cut := cutTagsDaemon(t)
	withTempHome(t)
	run(t, "init")
	cfg := mustConfig(t)
	run(t, "write", "--scope", "global", "--title", "Harbor", "--text", "the ferry leaves at noon")
	run(t, "index", "rebuild")

	cut.Store(true)
	got, err := defaultSearchForMCPFiltered(testCtx(t), cfg, "ferry", "", 5)
	if err != nil {
		t.Fatalf("search must degrade, not fail: %v", err)
	}
	if got.SemanticPath {
		t.Fatal("search took the semantic path with a model id from a cut-off /api/tags reply")
	}
	if len(got.Results) != 1 {
		t.Fatalf("keyword results = %d, want 1", len(got.Results))
	}
	if out := run(t, "config"); !strings.Contains(out, "UNREACHABLE") {
		t.Fatalf("mora config must disclose the unusable daemon:\n%s", out)
	}
}

// TestRebuildRefusesUndecodableTagsReply: a whole, valid JSON reply whose digest has the
// wrong type must stop the rebuild too. It used to count as "no digest listed", so the
// rebuild replaced the previous vectors with ones stamped with the bare model id.
func TestRebuildRefusesUndecodableTagsReply(t *testing.T) {
	t.Setenv("MORA_EMBEDDER", "")
	withTempHome(t)
	run(t, "init")
	cfg := mustConfig(t)
	run(t, "write", "--scope", "global", "--title", "Harbor", "--text", "the ferry leaves at noon")
	run(t, "index", "rebuild")
	before := embVectors(t, cfg)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"name":"nomic-embed-text:latest","digest":123}]}`))
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float64{0.6, 0.8}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")

	out, err := runErr(t, "index", "rebuild")
	if !errors.Is(err, errEmbedderUnavailable) || !strings.Contains(err.Error(), "/api/tags") {
		t.Fatalf("rebuild error = %v, want errEmbedderUnavailable naming /api/tags; output:\n%s", err, out)
	}
	if !embVectorsEqual(before, embVectors(t, cfg)) {
		t.Fatal("a refused rebuild must leave the previous vectors untouched")
	}
}
