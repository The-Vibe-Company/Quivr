package processing_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/processing"
)

// preparedWork is accepted text work in an ingestion batch: it counts every
// object written and every publication committed by either path.
type preparedWork struct {
	baselineVersion
	mu                       sync.Mutex
	puts, batched, published int
}

func (*preparedWork) Work(context.Context, string, string) (content.Work, bool, error) {
	return content.Work{ReceiptID: "receipt", RecordID: "record", VersionID: "version", Command: content.Command{
		SourceMediaType: "text/plain", Source: content.Source{CorpusID: "corpus"}, Content: content.Text{Kind: "text", Text: "a long article"},
	}}, false, nil
}
func (*preparedWork) Progress(context.Context, string, string, string, string) error { return nil }
func (s *preparedWork) Put(_ context.Context, _ string, b []byte) (content.Blob, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts++
	return content.Blob{Key: "object", Size: int64(len(b))}, nil
}

// Publish ends Run after the ordinary publication: only the objects written
// before it and where the publication was committed matter here.
func (s *preparedWork) Publish(context.Context, content.Work, content.Publication) error {
	s.published++
	return errors.New("publication observed")
}
func (s *preparedWork) CommitIngestion(_ context.Context, commits []content.IngestionCommit) []error {
	s.batched += len(commits)
	return make([]error, len(commits))
}

type preparedIndex struct{ baselineIndex }

func (preparedIndex) PrepareIndex(_ context.Context, _ string, _ content.Version, _ content.Segmentation) (content.Generation, error) {
	return content.Generation{ID: "generation", SpaceID: "example.baseline.text@1"}, nil
}

type pagedOwner struct{ baselineOwner }

func (o pagedOwner) Descriptor() processing.IngestionDescriptor {
	d := o.baselineOwner.Descriptor()
	d.Paged = true
	return d
}

// In an ingestion batch only an unpaged segments-only owner takes the
// prepared path; any other owner is refused before an object is written, so
// the ordinary path writes the normalized text and Manifest exactly once.
func TestPreparedPublicationWritesObjectsOnce(t *testing.T) {
	for _, tc := range []struct {
		name               string
		owner              processing.IngestionPlugin
		batched, published int
	}{
		{"segments-only owner prepares the publication", baselineOwner{}, 1, 0},
		{"paged owner publishes through the ordinary path", pagedOwner{}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &preparedWork{}
			contents := content.Service{Materialization: store, Receipts: store, RecordStore: store, Versions: store, Blobs: store, Baseline: store}
			service := processing.Service{Content: contents, Routing: generationRoute{generation: content.Generation{ID: "generation", SpaceID: "example.baseline.text@1"}},
				Retrieval: preparedIndex{}, Plugin: &processing.PluginDeriver{Content: contents, Plugin: tc.owner}}
			ctx, end := service.BeginIngestionBatch(t.Context())
			defer end()
			err := service.Run(ctx, "org", "receipt")
			if (tc.published == 0) != (err == nil) {
				t.Fatalf("Run: %v", err)
			}
			if store.puts != 2 || store.batched != tc.batched || store.published != tc.published {
				t.Fatalf("%d objects written, %d batched and %d ordinary publications; want 2, %d and %d", store.puts, store.batched, store.published, tc.batched, tc.published)
			}
		})
	}
}
