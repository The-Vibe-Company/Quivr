package weaviate_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/outbound"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
)

func answerMeta(w http.ResponseWriter, _ *http.Request, _ wireRequest) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"version":"1.39.14","grpcMaxMessageSize":104858000}`))
}

func refuseQuery(context.Context, wireRequest, []byte) ([]byte, error) {
	return nil, status.Error(codes.Internal, "the fake index answers no query")
}

// searchReachesGRPC sends one query, which goes over gRPC, and reports
// whether the fake index received it. The fake refuses the query, so the
// search itself fails either way.
func searchReachesGRPC(t *testing.T, w *wire) bool {
	t.Helper()
	store := w.open(t)
	g := content.Generation{ID: "generation", Collection: "QuivrTextV4", ProfileVersion: retrieval.ProfileVersion}
	_, _ = store.Search(context.Background(), []retrieval.Route{{CorpusID: "corpus", Generation: g}}, corpus.Scope{Organization: "org"}, retrieval.Request{Query: "lantern", Mode: "lexical"})
	for _, request := range w.Requests() {
		if request.Transport == "grpc" {
			return true
		}
	}
	return false
}

// tls.weaviate applies to REST and gRPC alike, as it does to the other
// dependencies.
func TestIndexTLSSettings(t *testing.T) {
	t.Run("a private CA is trusted on both transports", func(t *testing.T) {
		fake := serveTLS(t, answerMeta, refuseQuery)
		fake.TLS = outbound.TLS{CAFile: fake.CAFile}
		if err := fake.open(t).Ready(context.Background()); err != nil {
			t.Fatalf("REST: %v", err)
		}
		if !searchReachesGRPC(t, fake) {
			t.Fatal("gRPC did not reach the index")
		}
	})
	t.Run("system trust refuses the private CA", func(t *testing.T) {
		fake := serveTLS(t, answerMeta, refuseQuery)
		if err := fake.open(t).Ready(context.Background()); err == nil {
			t.Fatal("connected to an index the system does not trust")
		}
	})
	t.Run("server name verifies a certificate for another host", func(t *testing.T) {
		fake := serveTLS(t, answerMeta, refuseQuery)
		fake.TLS = outbound.TLS{CAFile: fake.CAFile, ServerName: "example.com"}
		if err := fake.open(t).Ready(context.Background()); err != nil {
			t.Fatalf("REST: %v", err)
		}
		if !searchReachesGRPC(t, fake) {
			t.Fatal("gRPC did not reach the index")
		}
		fake.TLS.ServerName = "index.internal"
		if err := fake.open(t).Ready(context.Background()); err == nil {
			t.Fatal("accepted a certificate that does not name the server")
		}
	})
}

// A redirect off the index's origin would carry the API key elsewhere.
func TestIndexRedirectsStayOnItsOrigin(t *testing.T) {
	var reached bool
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		answerMeta(w, r, wireRequest{})
	}))
	defer elsewhere.Close()
	fake := serve(t, func(w http.ResponseWriter, r *http.Request, _ wireRequest) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}, refuseQuery)
	fake.APIKey = "index-secret"

	if err := fake.open(t).Ready(context.Background()); err == nil {
		t.Fatal("readiness passed through a redirect off the index's origin")
	}
	if reached {
		t.Fatal("the request followed the redirect")
	}
}
