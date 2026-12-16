package embed

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeOllama serves /api/tags (reachability) and /api/embeddings (a fixed vector).
func fakeOllama(t *testing.T, vec []float64) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[]}`))
	})
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": vec})
	})
	return httptest.NewServer(mux)
}

func TestOllamaEmbedderNormalizes(t *testing.T) {
	srv := fakeOllama(t, []float64{3, 4}) // |v| = 5, should normalize to 0.6,0.8
	defer srv.Close()
	e := ollamaEmbedder{baseURL: srv.URL, model: "nomic-embed-text", dim: 2, client: &http.Client{Timeout: 5 * time.Second}}

	if !e.reachable() {
		t.Fatal("fake daemon should be reachable")
	}
	v, err := e.Embed("hello")
	if err != nil {
		t.Fatalf("reachable daemon should not error: %v", err)
	}
	var ss float64
	for _, x := range v {
		ss += float64(x) * float64(x)
	}
	if math.Abs(ss-1) > 1e-5 {
		t.Fatalf("ollama embedding not normalized: |v|^2 = %v", ss)
	}
	if e.ModelID() != "ollama:nomic-embed-text" {
		t.Fatalf("model id = %q", e.ModelID())
	}
}

// TestOllamaEmbedderFailsClosedWhenDown pins the D1 contract: an unreachable daemon
// makes Embed return errEmbedderUnavailable and NO vector — it never fabricates a
// zero/substitute vector (the pre-D1 behavior that let a mid-rebuild daemon death
// commit degraded vectors while the rebuild exited 0, the recorded incident).
func TestOllamaEmbedderFailsClosedWhenDown(t *testing.T) {
	e := ollamaEmbedder{baseURL: "http://127.0.0.1:1", model: "m", dim: 4, client: &http.Client{Timeout: 200 * time.Millisecond}}
	if e.reachable() {
		t.Fatal("nothing should be listening on port 1")
	}
	v, err := e.Embed("anything")
	if err == nil {
		t.Fatal("a down daemon must return an error, never a fabricated vector")
	}
	if !errors.Is(err, errEmbedderUnavailable) {
		t.Fatalf("error must wrap errEmbedderUnavailable, got %v", err)
	}
	if v != nil {
		t.Fatalf("failed embed must return a nil vector, got %v", v)
	}
}

func TestChooseEmbedderDefaultsToStatic(t *testing.T) {
	t.Setenv("MORA_EMBEDDER", "")
	e, err := chooseEmbedder()
	if err != nil {
		t.Fatalf("static default must not error: %v", err)
	}
	if id := e.ModelID(); id != "static-hash-v1" {
		t.Fatalf("default embedder = %q, want static", id)
	}
}

func TestChooseEmbedderOllamaWhenOptedInAndReachable(t *testing.T) {
	srv := fakeOllama(t, []float64{1, 0})
	defer srv.Close()
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	e, err := chooseEmbedder()
	if err != nil {
		t.Fatalf("reachable ollama must not error: %v", err)
	}
	if id := e.ModelID(); id != "ollama:nomic-embed-text" {
		t.Fatalf("opted-in embedder = %q, want ollama", id)
	}
}

// TestChooseEmbedderRefusesWhenUnreachable: an explicit ollama opt-in whose daemon is
// down FAILS CLOSED (errEmbedderUnavailable) — it never silently substitutes static
// (D2, mutation row 17). Was TestChooseEmbedderFallsBackWhenUnreachable.
func TestChooseEmbedderRefusesWhenUnreachable(t *testing.T) {
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", "http://127.0.0.1:1")
	e, err := chooseEmbedder()
	if err == nil {
		t.Fatalf("unreachable ollama must fail closed, got embedder %q", e.ModelID())
	}
	if !errors.Is(err, errEmbedderUnavailable) {
		t.Fatalf("error must wrap errEmbedderUnavailable, got %v", err)
	}
	if e != nil {
		t.Fatalf("failed resolution must return a nil embedder, got %q", e.ModelID())
	}
}

// TestChooseEmbedderRefusesNonLoopback is the zero-egress guard (codex I2): a
// remote MORA_OLLAMA_URL must never receive memory text. D2: this now fails closed
// (errEmbedderUnavailable) rather than silently substituting the static embedder.
func TestChooseEmbedderRefusesNonLoopback(t *testing.T) {
	t.Setenv("MORA_EMBEDDER", "ollama")
	for _, bad := range []string{"http://example.com:11434", "http://10.0.0.5:11434", "https://api.openai.com"} {
		t.Setenv("MORA_OLLAMA_URL", bad)
		e, err := chooseEmbedder()
		if err == nil {
			t.Fatalf("non-loopback %q must fail closed, got embedder %q", bad, e.ModelID())
		}
		if !errors.Is(err, errEmbedderUnavailable) {
			t.Fatalf("non-loopback %q error must wrap errEmbedderUnavailable, got %v", bad, err)
		}
	}
}

// TestDigestForModel locks the pure /api/tags → digest parser: it resolves a bare
// model name to its (":latest"-tagged) digest, matches an explicit tag exactly, and
// returns "" (caller falls back to the bare model id) for an absent model. Garbage is an error.
func TestDigestForModel(t *testing.T) {
	body := []byte(`{"models":[
		{"name":"nomic-embed-text:latest","model":"nomic-embed-text:latest","digest":"sha256:0a109f"},
		{"name":"llama3:8b","model":"llama3:8b","digest":"sha256:beef"}
	]}`)
	cases := []struct {
		model, want string
	}{
		{"nomic-embed-text", "sha256:0a109f"},        // bare name resolves via :latest
		{"nomic-embed-text:latest", "sha256:0a109f"}, // explicit :latest exact
		{"llama3:8b", "sha256:beef"},                 // explicit non-latest tag exact
		{"llama3", ""},                               // bare name with no :latest entry → no match
		{"missing-model", ""},                        // absent
	}
	for _, c := range cases {
		if got, err := digestForModel(body, c.model); err != nil || got != c.want {
			t.Errorf("digestForModel(%q) = %q, %v, want %q", c.model, got, err, c.want)
		}
	}
	for _, first := range []string{"", "sha256:first"} {
		two := []byte(`{"models":[{"name":"m","digest":"` + first + `"},{"name":"m:latest","digest":"sha256:second"}]}`)
		if got, err := digestForModel(two, "m"); err != nil || got != first {
			t.Errorf("two entries for one model = %q, %v, want the first digest %q", got, err, first)
		}
	}
	if got, err := digestForModel([]byte("not json"), "nomic-embed-text"); err == nil || got != "" {
		t.Errorf("garbage body should yield an error, got %q, %v", got, err)
	}
	if got, err := digestForModel([]byte(`{"models":[]}`), "nomic-embed-text"); err != nil || got != "" {
		t.Errorf("empty models should yield \"\", got %q, %v", got, err)
	}
}

// TestOllamaModelIDIncludesDigest: the per-vector model id carries the resolved
// digest so an `ollama pull` that re-resolves the same NAME to a new digest changes
// the id (→ stored vectors no longer match the query model → vec arm cleanly empties
// instead of silently mixing two embedding spaces). Empty digest falls back to the
// bare id so existing indexes / daemons that don't list a digest stay compatible.
func TestOllamaModelIDIncludesDigest(t *testing.T) {
	with := ollamaEmbedder{model: "nomic-embed-text", digest: "sha256:0a109f"}
	if got, want := with.ModelID(), "ollama:nomic-embed-text@sha256:0a109f"; got != want {
		t.Errorf("ModelID() with digest = %q, want %q", got, want)
	}
	without := ollamaEmbedder{model: "nomic-embed-text"}
	if got, want := without.ModelID(), "ollama:nomic-embed-text"; got != want {
		t.Errorf("ModelID() without digest = %q, want %q (must preserve old format)", got, want)
	}
}

// TestChooseEmbedderStampsDigest: end-to-end, a reachable daemon that lists the model
// with a digest yields a digest-stamped model id through the real resolver.
func TestChooseEmbedderStampsDigest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"name":"nomic-embed-text:latest","digest":"sha256:deadbeef"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	e, err := chooseEmbedder()
	if err != nil {
		t.Fatalf("reachable ollama must not error: %v", err)
	}
	if id, want := e.ModelID(), "ollama:nomic-embed-text@sha256:deadbeef"; id != want {
		t.Fatalf("digest-stamped embedder id = %q, want %q", id, want)
	}
	// D3: the digest is also exposed via Digest() for provenance stamping.
	if d, want := embedderDigestOf(e), "sha256:deadbeef"; d != want {
		t.Fatalf("embedderDigestOf = %q, want %q", d, want)
	}
}

// TestProbeFailsClosedOnBrokenTagsReply: a /api/tags reply that did not arrive whole
// says nothing about the model's digest. Reading it as "no digest listed" stamps the
// index with the bare model id, and every later search, which sees the full reply and
// the digest-stamped id, silently gets zero vector hits.
func TestProbeFailsClosedOnBrokenTagsReply(t *testing.T) {
	const full = `{"models":[{"name":"nomic-embed-text:latest","digest":"sha256:deadbeef"}]}`
	oversized := `{"models":[{"name":"nomic-embed-text:latest","digest":"sha256:deadbeef"}],"pad":"` +
		strings.Repeat("x", maxTagsBytes) + `"}`
	// Whitespace after the object leaves a valid JSON prefix at the cap, so only the
	// length check, not the JSON check, can see that the reply was clipped.
	paddedPastCap := `{"models":[]}` + strings.Repeat(" ", maxTagsBytes)
	cases := []struct {
		name          string
		contentLength string
		body          string
	}{
		{"connection drops mid-body", "500", full[:20]},
		{"clean EOF mid-JSON", "", full[:20]},
		{"not JSON", "", "not json"},
		{"empty body", "", ""},
		{"digest of the wrong JSON type", "", `{"models":[{"name":"nomic-embed-text:latest","digest":123}]}`},
		{"name of the wrong JSON type, matched by model", "", `{"models":[{"name":7,"model":"nomic-embed-text:latest","digest":"sha256:deadbeef"}]}`},
		{"exact name without digest, then :latest with a numeric digest", "", `{"models":[{"name":"nomic-embed-text"},{"name":"nomic-embed-text:latest","digest":123}]}`},
		{"exact name with a digest, then :latest with a numeric digest", "", `{"models":[{"name":"nomic-embed-text","digest":"sha256:deadbeef"},{"name":"nomic-embed-text:latest","digest":123}]}`},
		{"no models list", "", `{}`},
		{"null reply", "", `null`},
		{"null models list", "", `{"models":null}`},
		{"error object", "", `{"error":"loading"}`},
		{"models is not a list", "", `{"models":{}}`},
		{"valid JSON over the read cap", "", oversized},
		{"valid JSON prefix at the read cap", "", paddedPastCap},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, err := chooseAgainstTags(t, c.contentLength, c.body)
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("chooseEmbedder() = %v, %v; want ErrUnavailable", e, err)
			} else if !strings.Contains(err.Error(), "/api/tags") {
				t.Errorf("error must name the broken reply, not a daemon that is down: %v", err)
			}
		})
	}

	t.Run("wrong digest type keeps the JSON type error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"models":[{"name":"nomic-embed-text:latest","digest":123}]}`))
		}))
		defer srv.Close()
		digest, err := NewOllamaEmbedder(srv.URL, "nomic-embed-text", "", 768, srv.Client()).resolveDigest()
		var typeErr *json.UnmarshalTypeError
		if digest != "" || !errors.As(err, &typeErr) {
			t.Fatalf("resolveDigest() = %q, %v; want a wrapped *json.UnmarshalTypeError", digest, err)
		}
		if typeErr.Value != "number" || !strings.HasSuffix(typeErr.Field, "digest") {
			t.Errorf("type error = %+v, want a number in the digest field", typeErr)
		}
	})
}

// TestProbeAcceptsWholeTagsReplyWithoutDigest is the control: a complete reply that
// lists no digest for the model keeps the bare model id.
func TestProbeAcceptsWholeTagsReplyWithoutDigest(t *testing.T) {
	const empty = `{"models":[]}`
	for name, body := range map[string]string{
		"no models":              empty,
		"entry without digest":   `{"models":[{"name":"nomic-embed-text:latest"}]}`,
		"exactly at the cap":     empty + strings.Repeat(" ", maxTagsBytes-len(empty)),
		"other model has digest": `{"models":[{"name":"llama3:8b","digest":"sha256:beef"}]}`,
		"other model is broken":  `{"models":[{"name":"llama3:8b","digest":123}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			e, err := chooseAgainstTags(t, "", body)
			if err != nil {
				t.Fatalf("a whole reply must resolve: %v", err)
			}
			if got := e.ModelID(); got != "ollama:nomic-embed-text" {
				t.Fatalf("model id = %q, want the bare id", got)
			}
		})
	}
}

// TestProbeResolvesDigestFromWholeReply: a long model list, or a broken entry for another
// model, must not cost the configured model its digest.
func TestProbeResolvesDigestFromWholeReply(t *testing.T) {
	const entry = `{"name":"nomic-embed-text:latest","digest":"sha256:deadbeef"}`
	other := `{"name":"llama3:8b","digest":"sha256:beef"},`
	long := `{"models":[` + strings.Repeat(other, (2<<20)/len(other)) + entry + `]}`
	if len(long) <= 1<<20 || len(long) >= maxTagsBytes {
		t.Fatalf("long reply is %d bytes, want between 1 MiB and the cap", len(long))
	}
	for name, body := range map[string]string{
		"reply over 1 MiB":             long,
		"numeric digest before":        `{"models":[{"name":"llama3:8b","digest":123},` + entry + `]}`,
		"numeric digest after":         `{"models":[` + entry + `,{"name":"llama3:8b","digest":123}]}`,
		"other entry is not an object": `{"models":["llama3:8b",null,` + entry + `]}`,
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			t.Setenv("MORA_EMBEDDER", "ollama")
			t.Setenv("MORA_OLLAMA_URL", srv.URL)
			t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
			e, err := chooseEmbedder()
			if err != nil {
				t.Fatalf("a whole reply must resolve: %v", err)
			}
			if got, want := e.ModelID(), "ollama:nomic-embed-text@sha256:deadbeef"; got != want {
				t.Fatalf("model id = %q, want %q", got, want)
			}
		})
	}
}

// chooseAgainstTags resolves the embedder against a daemon that answers /api/tags with
// body, and checks that probe() agrees with the resolver. A contentLength longer than
// body makes the server drop the connection mid-body.
func chooseAgainstTags(t *testing.T, contentLength, body string) (Embedder, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentLength != "" {
			w.Header().Set("Content-Length", contentLength)
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MORA_EMBEDDER", "ollama")
	t.Setenv("MORA_OLLAMA_URL", srv.URL)
	t.Setenv("MORA_OLLAMA_MODEL", "nomic-embed-text")
	e, err := chooseEmbedder()
	probed := ollamaEmbedder{baseURL: srv.URL, model: "nomic-embed-text", client: &http.Client{Timeout: 5 * time.Second}}
	if digest, ok := probed.probe(); digest != "" || ok != (err == nil) {
		t.Errorf("probe() = %q, %v; want \"\", %v", digest, ok, err == nil)
	}
	return e, err
}

func TestIsLoopbackURL(t *testing.T) {
	for _, ok := range []string{"http://localhost:11434", "http://127.0.0.1:11434", "http://[::1]:11434"} {
		if !isLoopbackURL(ok) {
			t.Fatalf("%q should be loopback", ok)
		}
	}
	for _, bad := range []string{"http://example.com", "http://10.0.0.5", "http://169.254.1.1", "garbage"} {
		if isLoopbackURL(bad) {
			t.Fatalf("%q should NOT be loopback", bad)
		}
	}
}

// TestOllamaEmbedderTruncatesOversizedPrompt pins the context-length ladder: Ollama
// answers 500 {"error":"the input length exceeds the context length"} for a prompt
// denser than the model's window, and that is a property of the TEXT, not of the
// daemon. Embed must halve and retry rather than fail the call — one long memory
// used to abort an entire index rebuild.
func TestOllamaEmbedderTruncatesOversizedPrompt(t *testing.T) {
	const limit = 500 // pretend context window, in bytes of prompt
	var seen []int
	mux := http.NewServeMux()
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Prompt string `json:"prompt"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		seen = append(seen, len(in.Prompt))
		if len(in.Prompt) > limit {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "the input length exceeds the context length"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": []float64{3, 4}})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	e := ollamaEmbedder{baseURL: srv.URL, model: "m", dim: 2, client: &http.Client{Timeout: 5 * time.Second}}
	v, err := e.Embed(strings.Repeat("x", 4000))
	if err != nil {
		t.Fatalf("oversized prompt must embed from a truncated prefix, got %v", err)
	}
	if len(v) != 2 {
		t.Fatalf("vector len = %d, want 2", len(v))
	}
	if len(seen) != 4 { // 4000 -> 2000 -> 1000 -> 500
		t.Fatalf("attempt prompt sizes = %v, want one halving ladder down to the limit", seen)
	}
	if seen[len(seen)-1] > limit {
		t.Fatalf("final attempt %d exceeded the pretend window %d", seen[len(seen)-1], limit)
	}
}

// TestOllamaEmbedderSurfacesDaemonError pins the message contract: a healthy daemon
// that refuses one input must not be reported as an unreachable daemon.
func TestOllamaEmbedderSurfacesDaemonError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/embeddings", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "model \"m\" not found"})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	e := ollamaEmbedder{baseURL: srv.URL, model: "m", dim: 2, client: &http.Client{Timeout: 5 * time.Second}}
	v, err := e.Embed("hello")
	if v != nil {
		t.Fatal("a refused embed must return no vector")
	}
	if !errors.Is(err, errEmbedderUnavailable) {
		t.Fatalf("error must stay fail-closed, got %v", err)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error must carry the daemon's own message, got %v", err)
	}
}
