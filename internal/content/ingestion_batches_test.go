package content

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

type groupStore struct {
	MaterializationStore
	mu     sync.Mutex
	sizes  []int
	first  chan struct{}
	resume chan struct{}
}

func (s *groupStore) CommitIngestion(_ context.Context, commits []IngestionCommit) []error {
	s.mu.Lock()
	s.sizes = append(s.sizes, len(commits))
	n := len(s.sizes)
	s.mu.Unlock()
	if n == 1 {
		close(s.first)
		<-s.resume
	}
	return make([]error, len(commits))
}

// Ready commits that queue behind a running transaction share the next one,
// up to MaxIngestionCommitGroup members; the rest form another group.
func TestIngestionBatchGroupsUpToTheCommitCap(t *testing.T) {
	store := &groupStore{first: make(chan struct{}), resume: make(chan struct{})}
	ctx, closeBatch := Service{Materialization: store}.BeginIngestionBatch(context.Background())
	defer closeBatch()
	enqueue := func(id string, wg *sync.WaitGroup) {
		defer wg.Done()
		if ok, err := EnqueueIngestion(ctx, IngestionCommit{Organization: "org_a", RecordID: id}); !ok || err != nil {
			t.Errorf("enqueue %s: %v %v", id, ok, err)
		}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go enqueue("head", &wg)
	<-store.first
	b := ctx.Value(ingestionBatchKey{}).(*ingestionBatch)
	wg.Add(MaxIngestionCommitGroup + 1)
	for i := range MaxIngestionCommitGroup + 1 {
		go enqueue(fmt.Sprint(i), &wg)
	}
	// The buffer holds one full group; the extra commit waits to be queued.
	deadline := time.Now().Add(5 * time.Second)
	for len(b.requests) < MaxIngestionCommitGroup {
		if time.Now().After(deadline) {
			t.Fatalf("queued %d commits", len(b.requests))
		}
		runtime.Gosched()
	}
	close(store.resume)
	wg.Wait()
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.sizes) != 3 || store.sizes[0] != 1 || store.sizes[1] != MaxIngestionCommitGroup || store.sizes[2] != 1 {
		t.Fatalf("group sizes %v, want [1 %d 1]", store.sizes, MaxIngestionCommitGroup)
	}
}
