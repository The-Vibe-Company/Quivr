package weaviate_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// passageIndex serves the best-first passages of a fake vector index: passage
// i belongs to version i/perVersion, and a query for depth d gets the first d.
func passageIndex(total, perVersion int, depths *[]int) itemSearchTransport {
	return func(_ context.Context, query string) ([]byte, error) {
		depth := denseDepth(query)
		*depths = append(*depths, depth)
		rows := make([]itemSearchRow, min(depth, total))
		for i := range rows {
			d := 0.1 + float64(i)/1000
			rows[i] = itemSearchRow{Segment: fmt.Sprintf("seg-%04d", i), Version: fmt.Sprintf("v-%04d", i/perVersion), Distance: &d}
		}
		return itemSearchResponse(rows), nil
	}
}

// The grouped dense leg reads the passages of a Record in one request that
// covers the first depths of its doubling ladder, and returns what the ladder
// returned: the candidates of the first depth that holds enough Records.
func TestGroupedDenseLegAnswersTheDepthLadderInOneRequest(t *testing.T) {
	for _, c := range []struct {
		name                 string
		k, total, perVersion int
		wantDepths           []int
		wantRecords          int
	}{
		// 30 passages already hold 15 Records: the 64 fetched are cut at 30,
		// not used whole.
		{name: "first depth is enough", k: 15, total: 500, perVersion: 2, wantDepths: []int{64}, wantRecords: 15},
		// 2 passages per Record never reach 15 Records within 64: the ladder
		// ends at its cap, which the single request already covers.
		{name: "ladder ends at its cap", k: 15, total: 500, perVersion: 5, wantDepths: []int{64}, wantRecords: 13},
		// The index holds fewer passages than asked for.
		{name: "index exhausted", k: 15, total: 20, perVersion: 5, wantDepths: []int{64}, wantRecords: 4},
		// A deep pool starts above the floor and still refills past a full answer.
		{name: "deep pool refills", k: 100, total: 5000, perVersion: 3, wantDepths: []int{200, 400}, wantRecords: 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			var depths []int
			hits, err := runItemSearch(t.Context(), passageIndex(c.total, c.perVersion, &depths), retrieval.Request{
				Query: "harbour", Mode: "semantic", Vector: []float32{1}, GroupBy: "record", K: c.k,
			})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(depths, c.wantDepths) {
				t.Fatalf("index depths = %v, want %v", depths, c.wantDepths)
			}
			versions := map[string]bool{}
			for _, h := range hits {
				versions[h.VersionID] = true
			}
			if len(hits) != c.wantRecords || len(versions) != c.wantRecords {
				t.Fatalf("%d hits over %d Records, want %d Records once each", len(hits), len(versions), c.wantRecords)
			}
		})
	}
}

// An ungrouped dense leg asks for exactly its limit, once.
func TestUngroupedDenseLegAsksForItsLimitOnce(t *testing.T) {
	var depths []int
	hits, err := runItemSearch(t.Context(), passageIndex(500, 1, &depths), retrieval.Request{
		Query: "harbour", Mode: "semantic", Vector: []float32{1}, K: 15,
	})
	if err != nil || len(hits) != 15 || !slices.Equal(depths, []int{15}) {
		t.Fatalf("hits %d, depths %v, err %v; want 15 hits from one request of 15", len(hits), depths, err)
	}
}

// With a pending vector the keyword leg reaches the index before the vector
// exists, and the dense leg carries the vector once it does.
func TestHybridKeywordLegDoesNotWaitForThePendingVector(t *testing.T) {
	pending, resolve := retrieval.NewPendingVector()
	keywordSeen := make(chan struct{})
	var once sync.Once
	var denseVectors atomic.Int64
	transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
		d := 0.1
		row := itemSearchRow{Segment: "seg-0", Version: "v-0", Score: "1", Distance: &d}
		switch {
		case strings.Contains(query, "nearVector:"):
			if strings.Contains(query, "vector:[1,2]") {
				denseVectors.Add(1)
			}
		case strings.Contains(query, "bm25:"):
			once.Do(func() { close(keywordSeen) })
		}
		return itemSearchResponse([]itemSearchRow{row}), nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := runItemSearch(t.Context(), transport, retrieval.Request{Query: "harbour", Mode: "hybrid", Pending: pending, GroupBy: "record", K: 5})
		done <- err
	}()
	select {
	case <-keywordSeen:
	case err := <-done:
		t.Fatalf("search ended before the vector resolved: %v", err)
	}
	resolve([]float32{1, 2}, nil)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if denseVectors.Load() == 0 {
		t.Fatal("the dense leg never queried with the resolved vector")
	}
}

// A vector that fails to encode fails the search with its own error.
func TestPendingVectorFailureFailsTheSearch(t *testing.T) {
	pending, resolve := retrieval.NewPendingVector()
	resolve(nil, retrieval.ErrQueryTooLong)
	transport := itemSearchTransport(func(context.Context, string) ([]byte, error) {
		d := 0.1
		return itemSearchResponse([]itemSearchRow{{Segment: "seg-0", Version: "v-0", Score: "1", Distance: &d}}), nil
	})
	_, err := runItemSearch(t.Context(), transport, retrieval.Request{Query: "harbour", Mode: "hybrid", Pending: pending, GroupBy: "record", K: 5})
	if !errors.Is(err, retrieval.ErrQueryTooLong) {
		t.Fatalf("error = %v, want the encoder's ErrQueryTooLong", err)
	}
}
