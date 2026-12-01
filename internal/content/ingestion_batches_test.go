package content

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
)

type groupStore struct {
	MaterializationStore
	sizes  []int
	first  chan struct{}
	resume chan struct{}
}

func (s *groupStore) CommitIngestion(_ context.Context, commits []IngestionCommit) []error {
	s.sizes = append(s.sizes, len(commits))
	if len(s.sizes) == 1 {
		close(s.first)
		<-s.resume
	}
	return make([]error, len(commits))
}

// Ready commits that queue behind a running transaction share the next one,
// up to MaxIngestionCommitGroup members; the rest form another group.
func TestIngestionBatchGroupsUpToTheCommitCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &groupStore{first: make(chan struct{}), resume: make(chan struct{})}
		ctx, closeBatch := Service{Materialization: store}.BeginIngestionBatch(context.Background())
		defer closeBatch()
		enqueue := func(id string) {
			if ok, err := EnqueueIngestion(ctx, IngestionCommit{Organization: "org_a", RecordID: id}); !ok || err != nil {
				t.Errorf("enqueue %s: %v %v", id, ok, err)
			}
		}
		var wg sync.WaitGroup
		wg.Go(func() { enqueue("head") })
		<-store.first
		for i := range MaxIngestionCommitGroup + 1 {
			wg.Go(func() { enqueue(fmt.Sprint(i)) })
		}
		// With the first commit blocked, a full group queues and the extra
		// sender blocks. The fake clock stays still while the batcher drains
		// that group, then advances to flush the final partial group.
		synctest.Wait()
		close(store.resume)
		wg.Wait()
		want := []int{1, MaxIngestionCommitGroup, 1}
		if !slices.Equal(store.sizes, want) {
			t.Fatalf("group sizes %v, want %v", store.sizes, want)
		}
	})
}
