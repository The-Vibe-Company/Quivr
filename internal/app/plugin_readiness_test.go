package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/lifecycle"
	"github.com/The-Vibe-Company/quivr/internal/plugins"
	"github.com/The-Vibe-Company/quivr/internal/plugins/devhost"
)

type discoveryRoundTripper func(*http.Request) (*http.Response, error)

func (f discoveryRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestReadinessRejectsStaleSidecarAndRequestsRecoverableRestart(t *testing.T) {
	config := plugins.PinConfig{
		Manifest: "../../sdks/go/examples/hash-embedder/quivr-plugin.yaml",
		Endpoint: "http://127.0.0.1:9900",
		Spaces:   map[string]string{"example.hash_embedder.small": plugins.SpaceServed},
	}
	pin, err := plugins.LoadPin(config)
	if err != nil {
		t.Fatal(err)
	}
	set, err := plugins.NewPinSet([]*plugins.Pin{pin})
	if err != nil {
		t.Fatal(err)
	}
	live, err := plugins.NewLive("active", set)
	if err != nil {
		t.Fatal(err)
	}
	watch := &sidecarReadiness{live: live, configured: set}
	loops := lifecycle.New()
	defer loops.Close()
	probe := readinessProbe(loops, func(context.Context) error { return watch.ready() }, &IndexMaintenance{})
	assertStatus := func(want int) {
		t.Helper()
		response := httptest.NewRecorder()
		probe.ServeHTTP(response, httptest.NewRequest("GET", "/readyz", nil))
		if response.Code != want {
			t.Fatalf("readiness returned %d, want %d", response.Code, want)
		}
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	version := pin.Manifest.Version
	t.Cleanup(func() { devhost.SetTransport(nil) })
	devhost.SetTransport(discoveryRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v0/discovery" {
			t.Errorf("sidecar requested %s, want /v0/discovery", r.URL.Path)
		}
		body, _ := json.Marshal(map[string]any{
			"plugin_api":      pin.PluginAPI(),
			"plugin":          map[string]string{"id": pin.Manifest.ID, "version": version},
			"manifest_digest": digest,
			"contributions":   pin.Manifest.Contributions.Names(),
		})
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}))
	for range sidecarRestartAfter - 1 {
		if restart := watch.poll(t.Context()); restart != nil {
			t.Fatal("transient mismatch requested a restart")
		}
		assertStatus(http.StatusServiceUnavailable)
	}
	if restart := watch.poll(t.Context()); restart == nil || restart.Manifest.ID != pin.Manifest.ID {
		t.Fatal("persistent mismatch did not request sidecar recovery")
	}
	assertStatus(http.StatusServiceUnavailable)
	digest = pin.ManifestDigest
	if restart := watch.poll(t.Context()); restart != nil {
		t.Fatal("recovered sidecar still needs a restart")
	}
	assertStatus(http.StatusNoContent)
	version = "99.0.0"
	watch.poll(t.Context())
	assertStatus(http.StatusServiceUnavailable)
}
