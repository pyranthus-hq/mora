package embed

import (
	"bytes"
	"context"

	"encoding/json"
	"errors"
	"fmt"
	"github.com/pyranthus-hq/mora/internal/config"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Ollama opt-in: when MORA_EMBEDDER=ollama and a local daemon answers, embeddings
// come from a transformer model (e.g. nomic-embed-text) instead of the built-in
// static embedder. This is the ONLY path that touches a network socket, it is
// strictly opt-in (never the default), and it only talks to localhost — the
// zero-egress thesis holds (no data leaves the machine). If an opted-in daemon is
// unreachable, resolution FAILS CLOSED (errEmbedderUnavailable) — it never silently
// substitutes the static embedder (HEALTH-12, D2); callers propagate the error.

// ollamaEmbedder calls a local Ollama daemon's /api/embeddings endpoint.
type OllamaEmbedder struct {
	baseURL string
	model   string
	digest  string // resolved model digest from /api/tags; "" when the daemon doesn't list it
	dim     int
	client  *http.Client
}

func (e OllamaEmbedder) Dim() int { return e.dim }

// ModelID is stamped on every stored vector and used as the query-time match key.
// It carries the resolved model digest when known: an `ollama pull` that re-resolves
// the same model NAME to new weights produces a new digest → a new ModelID → the
// already-stored vectors no longer match the query model, so the vector arm cleanly
// empties (FTS + graph still answer) instead of silently comparing vectors from two
// different embedding spaces. With no digest it degrades to the bare "ollama:<model>"
// form, which keeps indexes built by older binaries (or daemons that don't list a
// digest) compatible.
func (e OllamaEmbedder) ModelID() string {
	if e.digest == "" {
		return "ollama:" + e.model
	}
	return "ollama:" + e.model + "@" + e.digest
}

// digestForModel extracts the content digest of `model` from an Ollama /api/tags
// response body. Ollama resolves a bare name (e.g. "nomic-embed-text") to its
// ":latest" tag, so a bare name matches both an exact entry and the ":latest"-tagged
// one. Returns "" if the reply lists models but no digest for this one; the caller then
// uses the bare model id. The first matching entry's digest wins, even when it is empty,
// but every entry is read: a reply with no models list, or with any entry for this model
// that does not decode, is an error, never "no digest". Each entry decodes on its own, so
// a broken entry for another model does not matter.
func digestForModel(tagsBody []byte, model string) (string, error) {
	var out struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(tagsBody, &out); err != nil {
		return "", err
	}
	if out.Models == nil { // absent or null; an empty list is non-nil
		return "", errors.New("the reply has no models list")
	}
	digest, found := "", false
	for _, raw := range out.Models {
		var m struct {
			Name   string `json:"name"`
			Model  string `json:"model"`
			Digest string `json:"digest"`
		}
		// On a wrong-typed field Unmarshal still fills the others, so the names tell
		// whether the broken entry is the configured model's.
		err := json.Unmarshal(raw, &m)
		latest := model + ":latest"
		if m.Name != model && m.Name != latest && m.Model != model && m.Model != latest {
			continue
		}
		if err != nil {
			return "", err
		}
		if !found {
			digest, found = m.Digest, true
		}
	}
	return digest, nil
}

// Digest returns the resolved Ollama model digest ("" when the daemon didn't list
// one). It is stamped as index provenance (embedder_digest) so a later `ollama pull`
// that re-resolves the same NAME to new weights is detectable (HEALTH-12, D3).
func (e OllamaEmbedder) Digest() string { return e.digest }

// Embed calls the daemon and returns an error on ANY transport/decode failure — it
// NEVER fabricates a zero vector. The pre-D1 code returned a dim-length zero slice on
// failure "to never crash indexing"; that is exactly how a daemon that died
// mid-rebuild committed zero vectors stamped with the real Ollama model id and the
// rebuild still exited 0 (the recorded incident, HEALTH-12). A real error lets the
// rebuild tx roll back to the last good index (index.go's deferred tx.Rollback).
func (e OllamaEmbedder) Embed(text string) ([]float32, error) {
	in := text
	for {
		vec, tooLong, err := e.embedOnce(in)
		if err == nil {
			return vec, nil
		}
		// A prompt the model cannot fit is a property of THIS text, not of the
		// daemon: failing the call would abort a whole rebuild over a handful of
		// long memories (four of 1,156 in the recorded vault). Halve and retry —
		// a truncated prefix is a degraded vector, never a fabricated one, and the
		// floor keeps a pathological input from looping.
		runes := []rune(in)
		if !tooLong || len(runes) <= embedTruncFloor {
			return nil, err
		}
		in = string(runes[:len(runes)/2])
	}
}

// embedTruncFloor bounds the halving ladder in Embed: below this rune count a
// context-length refusal is no longer plausibly about input size, so it surfaces.
const embedTruncFloor = 256

// embedOnce performs one /api/embeddings call. tooLong reports whether the daemon
// refused this prompt for exceeding the model's context window (Ollama answers 500
// with {"error":"the input length exceeds the context length"}) — the ONE failure
// Embed retries. Every other failure is returned as errEmbedderUnavailable carrying
// the daemon's own message, so a healthy daemon refusing one input no longer reads
// as "start the Ollama daemon".
func (e OllamaEmbedder) embedOnce(text string) ([]float32, bool, error) {
	reqBody, _ := json.Marshal(map[string]string{"model": e.model, "prompt": text})
	resp, err := e.client.Post(e.baseURL+"/api/embeddings", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return nil, false, fmt.Errorf("%w: %v", errEmbedderUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, fmt.Errorf("%w: reading /api/embeddings: %v", errEmbedderUnavailable, err)
	}
	var out struct {
		Embedding []float64 `json:"embedding"`
		Error     string    `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, false, fmt.Errorf("%w: decoding /api/embeddings: %v", errEmbedderUnavailable, err)
	}
	if len(out.Embedding) == 0 {
		msg := out.Error
		if msg == "" {
			msg = "/api/embeddings returned an empty vector"
		}
		return nil, strings.Contains(out.Error, "exceeds the context length"), fmt.Errorf("%w: %s", errEmbedderUnavailable, msg)
	}
	vec := make([]float32, len(out.Embedding))
	for i, v := range out.Embedding {
		vec[i] = float32(v)
	}
	normalize(vec) // RRF/cosine assume unit vectors; Ollama returns unnormalized
	return vec, false, nil
}

// isLoopbackURL reports whether the URL's host is localhost or a loopback IP, so
// the opt-in Ollama path can never send memory text off the machine.
func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// maxTagsBytes caps how much of a /api/tags reply is read. A longer reply is refused,
// not clipped: the model's digest could sit past the cap. The cap only bounds memory, so it
// sits far above any real model list.
const maxTagsBytes = 32 << 20

// resolveDigest does one GET /api/tags: it checks that the daemon answers quickly and
// returns the digest of e.model ("" if a complete reply doesn't list one).
// Reachability and digest resolution share the single request — no extra round-trip.
//
// A reply that did not arrive whole, or that digestForModel refuses, is an ERROR, never
// "no digest". Falling back to the bare model id there let a rebuild stamp every vector
// with an id that later searches, seeing the full reply, never match: zero vector hits
// and no warning.
func (e OllamaEmbedder) resolveDigest() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.baseURL+"/api/tags", nil)
	if err != nil {
		return "", fmt.Errorf("the Ollama daemon at %s is unreachable: %v", e.baseURL, err)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the Ollama daemon at %s is unreachable: %v", e.baseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the Ollama daemon at %s answered /api/tags with HTTP %d", e.baseURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTagsBytes+1)) // +1 tells "at the cap" from "over it"
	if err != nil {
		return "", fmt.Errorf("the /api/tags reply from %s was cut off: %v", e.baseURL, err)
	}
	if len(body) > maxTagsBytes {
		return "", fmt.Errorf("the /api/tags reply from %s is over %d bytes", e.baseURL, maxTagsBytes)
	}
	if !json.Valid(body) {
		return "", fmt.Errorf("the /api/tags reply from %s is not complete JSON", e.baseURL)
	}
	digest, err := digestForModel(body, e.model)
	if err != nil {
		return "", fmt.Errorf("decoding the /api/tags reply from %s: %w", e.baseURL, err)
	}
	return digest, nil
}

// probe is resolveDigest for callers that only need to know whether it worked.
func (e OllamaEmbedder) probe() (digest string, ok bool) {
	digest, err := e.resolveDigest()
	return digest, err == nil
}

// reachable reports whether the daemon answers a cheap request quickly.
func (e OllamaEmbedder) reachable() bool { _, ok := e.probe(); return ok }

// chooseEmbedderFor resolves the active embedder for a config, honoring (in order):
//  1. the MORA_EMBEDDER env var when SET — incl. "" → static. This is the
//     CI-determinism knob (the eval forces "") and the power-user/per-host override.
//  2. cfg.Embedder from config.toml — the DURABLE opt-in that makes both the CLI and
//     the MCP server use semantic retrieval without fragile per-host env wiring.
//  3. the static-hash floor.
//
// Index-time and query-time both call this with the SAME cfg, so the model id stored
// per vector matches the query model (a mismatch just empties the vector arm — the
// FTS + graph arms still answer).
func chooseEmbedderFor(cfg config.Config) (Embedder, error) {
	pref, ok := cfg.EmbedderPref()
	if !ok {
		pref = cfg.Embedder // env unset ⇒ fall back to the durable config opt-in
	}
	return embedderForPref(pref)
}

// chooseEmbedder is the env-only resolver, retained for call sites and tests that
// have no Config in hand. It is exactly chooseEmbedderFor with an empty config.
func chooseEmbedder() (Embedder, error) { return embedderForPref(os.Getenv("MORA_EMBEDDER")) }

// errEmbedderUnavailable is the fail-closed sentinel (HEALTH-12): an EXPLICIT
// `ollama` preference whose daemon is unreachable, whose /api/tags reply is broken, or
// whose URL is non-loopback resolves to this error, NEVER a silent static substitute. It is the ONE
// load-bearing gate (Packet D2): every caller propagates it. Write paths hard-fail
// (a rebuild refuses rather than re-embedding the whole vault with the static
// fallback); read paths degrade visibly to FTS and redden the health banner.
var errEmbedderUnavailable = errors.New("configured embedder (ollama) is unavailable; refusing to substitute the static embedder — start the Ollama daemon, fix MORA_OLLAMA_URL, or set embedder=static")

// embedderForPref maps a resolved preference string to an Embedder. "ollama" yields
// the local Ollama embedder ONLY when the daemon gives a complete /api/tags reply and
// the URL is loopback; anything else returns errEmbedderUnavailable
// (it NEVER substitutes the static embedder — that silent swap is the recorded
// incident). Anything else (incl. "") is the deterministic static floor, which
// cannot fail.
func embedderForPref(pref string) (Embedder, error) {
	if pref != "ollama" {
		return defaultEmbedder(), nil
	}
	base := os.Getenv("MORA_OLLAMA_URL")
	if base == "" {
		base = "http://localhost:11434"
	}
	// Zero-egress guard: Embed POSTs memory text to this host, so refuse any
	// non-loopback URL — memory bytes must never leave the machine (codex I2). This
	// is a fail-closed refusal, NOT a silent fall back to static: an explicit ollama
	// opt-in pointed at a bad URL must be visible, never quietly downgraded.
	if !isLoopbackURL(base) {
		return nil, fmt.Errorf("%w: MORA_OLLAMA_URL %q is not loopback (memory text must never leave the machine)", errEmbedderUnavailable, base)
	}
	model := os.Getenv("MORA_OLLAMA_MODEL")
	if model == "" {
		model = "nomic-embed-text"
	}
	e := OllamaEmbedder{baseURL: base, model: model, dim: 768, client: &http.Client{Timeout: 30 * time.Second}}
	digest, err := e.resolveDigest()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errEmbedderUnavailable, err)
	}
	e.digest = digest // stamp the resolved digest into ModelID() (see ollamaEmbedder.ModelID)
	return e, nil
}

// ErrUnavailable is returned when an explicit Ollama preference cannot be honored safely.
var ErrUnavailable = errEmbedderUnavailable

func ChooseFor(cfg config.Config) (Embedder, error) { return chooseEmbedderFor(cfg) }
func Choose() (Embedder, error)                     { return chooseEmbedder() }
func NewOllamaEmbedder(baseURL, model, digest string, dim int, client *http.Client) OllamaEmbedder {
	return OllamaEmbedder{baseURL: baseURL, model: model, digest: digest, dim: dim, client: client}
}
func (e OllamaEmbedder) Probe() (string, bool) { return e.probe() }
func (e OllamaEmbedder) Reachable() bool       { return e.reachable() }

type ollamaEmbedder = OllamaEmbedder

func embedderDigestOf(e Embedder) string {
	if d, ok := e.(interface{ Digest() string }); ok {
		return d.Digest()
	}
	return ""
}
func DigestOf(e Embedder) string { return embedderDigestOf(e) }
