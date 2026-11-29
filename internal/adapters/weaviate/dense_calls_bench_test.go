package weaviate_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

// denseDepth is the limit of a Weaviate query in the test transport.
func denseDepth(query string) int {
	rest := query[strings.LastIndex(query, "limit:")+len("limit:"):]
	if end := strings.IndexAny(rest, "), }"); end > 0 {
		rest = rest[:end]
	}
	n, _ := strconv.Atoi(rest)
	return n
}

// Index round trips of one grouped hybrid query whose first passages repeat
// few Records, as when each Record has several matching passages. Run it on
// the base commit and on this change to compare dense_calls/op.
func BenchmarkGroupedHybridIndexCalls(b *testing.B) {
	for _, perVersion := range []int{2, 5} {
		b.Run(fmt.Sprintf("passages_per_record=%d", perVersion), func(b *testing.B) {
			var dense, other atomic.Int64
			transport := itemSearchTransport(func(_ context.Context, query string) ([]byte, error) {
				depth := denseDepth(query)
				if !strings.Contains(query, "nearVector:") {
					other.Add(1)
				} else {
					dense.Add(1)
				}
				rows := make([]itemSearchRow, depth)
				for i := range rows {
					d := 0.1 + float64(i)/1000
					rows[i] = itemSearchRow{Segment: fmt.Sprintf("seg-%04d", i), Version: fmt.Sprintf("v-%04d", i/perVersion), Score: "0.5", Distance: &d}
				}
				return itemSearchResponse(rows), nil
			})
			q := retrieval.Request{Query: "harbour", Mode: "hybrid", Vector: make([]float32, 8), GroupBy: "record", K: 15}
			b.ReportAllocs()
			for range b.N {
				if _, err := runItemSearch(context.Background(), transport, q); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(dense.Load())/float64(b.N), "dense_calls/op")
			b.ReportMetric(float64(other.Load())/float64(b.N), "other_calls/op")
		})
	}
}
