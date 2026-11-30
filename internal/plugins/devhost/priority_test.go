package devhost_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// Protects lane propagation: segment_and_embed names the caller's work queue
// class in a header, live by default, without changing the request body.
func TestInvokeSegmentAndEmbedNamesWorkQueueClass(t *testing.T) {
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"unclassified": {context.Background(), workqueue.Live},
		"live":         {workqueue.WithClass(context.Background(), workqueue.Live), workqueue.Live},
		"bulk":         {workqueue.WithClass(context.Background(), workqueue.Bulk), workqueue.Bulk},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Values(devhost.PriorityHeader)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"segments": []}`))
			}))
			defer server.Close()
			if _, err := devhost.InvokeSegmentAndEmbed(tc.ctx, server.URL, []byte(`{}`), 1<<20, func([]byte) []plugins.Issue { return nil }); err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0] != tc.want {
				t.Fatalf("%s header %q, want [%q]", devhost.PriorityHeader, got, tc.want)
			}
		})
	}
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Values(devhost.PriorityHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer server.Close()
	if _, err := devhost.InvokeEmbedQuery(workqueue.WithClass(context.Background(), workqueue.Bulk), server.URL, []byte(`{}`), func([]byte) []plugins.Issue { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("embed_query carried %s %q, want none", devhost.PriorityHeader, got)
	}
}
