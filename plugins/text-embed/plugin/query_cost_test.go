package plugin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// fieldCounter counts a row as its words plus the special-token reserve, far
// fewer tokens than bytes, and counts its exchanges. fail makes it refuse.
type fieldCounter struct {
	calls atomic.Int32
	fail  bool
}

func (c *fieldCounter) Encode(_ context.Context, inputs []tokenInput) ([]tokenEncoding, error) {
	c.calls.Add(1)
	if c.fail {
		return nil, errTokenizer
	}
	out := make([]tokenEncoding, len(inputs))
	for i, in := range inputs {
		out[i].Tokens = len(strings.Fields(in.Text)) + specialTokens
	}
	return out, nil
}

// queryOfInputBytes is a query whose rendered model input is n bytes long.
func queryOfInputBytes(t *testing.T, c configuration, n int) string {
	t.Helper()
	overhead := len(c.queryInput(""))
	if n <= overhead {
		t.Fatalf("input of %d bytes is shorter than the query template", n)
	}
	query := strings.Repeat("harbor ", (n-overhead)/7+1)[:n-overhead]
	if got := len(c.queryInput(query)); got != n {
		t.Fatalf("rendered input is %d bytes, want %d", got, n)
	}
	return query
}

// Owns the query admission count: a query whose token bound (its bytes, its
// non-ASCII bytes at their largest normalized expansion, and the
// special-token reserve) fits max_tokens_per_segment is encoded without a
// tokenizer exchange, on the remote and the local query lane alike; one byte
// more is counted exactly once, admitted when its tokens fit and refused as
// query_limit, with no provider call, when they do not.
func TestQueryWithinByteBoundSkipsTokenizer(t *testing.T) {
	for _, lane := range []string{"remote", "local"} {
		t.Run(lane, func(t *testing.T) {
			c := testConfig("openai", "http://127.0.0.1:9")
			bound := c.MaxTokens - specialTokens
			// An admitted local query reports a failed count as unavailable.
			tokenizerFailure := "tokenizer_unavailable"
			if lane == "local" {
				tokenizerFailure = "provider_unavailable"
			}
			for _, tc := range []struct {
				name      string
				text      string // a literal query instead of one of bytes
				bytes     int
				words     bool // spaced words: few tokens; otherwise one long word per byte budget
				fail      bool
				wantCalls int32
				wantCode  string
			}{
				{name: "at the bound", bytes: bound, words: true, wantCalls: 0},
				{name: "one byte past the bound, few tokens", bytes: bound + 1, words: true, wantCalls: 1},
				{name: "far past the bound, few tokens", bytes: 4 * c.MaxTokens, words: true, wantCalls: 1},
				{name: "past the bound, too many tokens", bytes: 4 * c.MaxTokens, wantCalls: 1, wantCode: "query_limit"},
				{name: "past the bound, tokenizer fails", bytes: bound + 1, words: true, fail: true, wantCalls: 1, wantCode: tokenizerFailure},
				{name: "at the bound, tokenizer would fail", bytes: bound, words: true, fail: true, wantCalls: 0},
				{name: "short accented query", text: "décision budgétaire du conseil", wantCalls: 0},
				// 480 bytes fit the limit, but NFKC could expand each ligature
				// to 18 characters: only an exact count admits it.
				{name: "few bytes, large normalized expansion", text: strings.Repeat("\ufdfa", 160), wantCalls: 1},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var sent atomic.Int32
					client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						sent.Add(1)
						body := `{"data":[{"index":0,"embedding":` + floatJSON(encodingVector) + `}]}`
						return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
					})}
					counter := &fieldCounter{fail: tc.fail}
					i := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
					i.provider.client, i.provider.counter = client, counter
					if lane == "local" {
						local := c
						local.Auth, local.RequestTimeoutMS, local.MaxRetries = "none", 1000, 0
						i.queries = &provider{config: local, counter: counter, log: i.provider.log, local: true, gate: newProviderGate(4), client: client}
					}
					query := tc.text
					if query == "" {
						query = queryOfInputBytes(t, c, tc.bytes)
					}
					if tc.text == "" && !tc.words {
						// One word per two bytes: about twice the token limit.
						query = strings.Repeat("a ", tc.bytes)[:len(query)]
					}
					vector, err := i.EmbedQuery(t.Context(), queryRequest(c, query))
					if got := counter.calls.Load(); got != tc.wantCalls {
						t.Fatalf("%d tokenizer exchanges, want %d", got, tc.wantCalls)
					}
					if tc.wantCode == "" {
						if err != nil || len(vector) != c.Dimensions || sent.Load() != 1 {
							t.Fatalf("vector %v, err %v, provider calls %d", vector, err, sent.Load())
						}
						return
					}
					var refusal *quivrplugin.IngestError
					if !errors.As(err, &refusal) || refusal.Code != tc.wantCode || sent.Load() != 0 {
						t.Fatalf("err %v, provider calls %d; want %s and no provider call", err, sent.Load(), tc.wantCode)
					}
				})
			}
		})
	}
}

// BenchmarkQueryTokenizerExchange is the query-lane count a query within the
// byte bound no longer waits for: one exchange with the helper process, and
// the queue for its two query slots when searches arrive together.
func BenchmarkQueryTokenizerExchange(b *testing.B) {
	counter := newFakeLocalTokenizer(b).queryCounter()
	input := []tokenInput{{Text: "task: search result | query: harbor budget vote", Special: true}}
	if _, err := counter.Encode(context.Background(), input); err != nil {
		b.Fatal(err)
	}
	b.Run("serial", func(b *testing.B) {
		for b.Loop() {
			if _, err := counter.Encode(context.Background(), input); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("parallel", func(b *testing.B) {
		b.SetParallelism(4)
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := counter.Encode(context.Background(), input); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
