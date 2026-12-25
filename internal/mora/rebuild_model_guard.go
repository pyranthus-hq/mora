package mora

import (
	"errors"
	"fmt"
)

var errModelChangedDuringRebuild = errors.New("the Ollama model changed during the index rebuild; the rebuild was rolled back; run: mora index rebuild")

// rebuildEmbedder refuses to return a vector unless the model still has the id the
// rebuild stamps on every row. An Ollama embed call names only the model, and its
// reply does not say which digest answered, so a model update during a rebuild would
// otherwise store vectors of the new version under the old digest.
//
// The id is checked before the first embed and after every one, not once at the end:
// an end check misses a model that changed and was restored in between.
type rebuildEmbedder struct {
	Embedder
	resolve func() (Embedder, error) // asks the daemon for the model it serves now
	checked bool
}

// guardRebuildModel wraps emb for one rebuild. The static embedder cannot change.
func guardRebuildModel(cfg Config, emb Embedder) Embedder {
	if !embedderIsSemantic(emb) {
		return emb
	}
	return &rebuildEmbedder{Embedder: emb, resolve: func() (Embedder, error) { return chooseEmbedderFor(cfg) }}
}

func (e *rebuildEmbedder) Embed(text string) ([]float32, error) {
	if !e.checked {
		if err := e.check(); err != nil {
			return nil, err
		}
		e.checked = true
	}
	vec, err := e.Embedder.Embed(text)
	if err != nil {
		return nil, err
	}
	if err := e.check(); err != nil {
		return nil, err
	}
	return vec, nil
}

func (e *rebuildEmbedder) check() error {
	now, err := e.resolve()
	if err != nil {
		return err
	}
	if now.ModelID() != e.ModelID() {
		return fmt.Errorf("%w (was %s, now %s)", errModelChangedDuringRebuild, e.ModelID(), now.ModelID())
	}
	return nil
}
