package plugin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeUsesRoleExecutionSettings(t *testing.T) {
	t.Setenv("QUIVR_MULTIMODAL_EMBED_CONFIG", "")
	c, err := parseConfiguration([]byte(`{
		"format":"openai","base_url":"http://127.0.0.1:8081/v1","auth":"none",
		"model":"google/embeddinggemma-2","dimensions":768,"max_concurrent_requests":16
	}`))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := c.manifest([]string{"multimodal-embed"})
	if err != nil {
		t.Fatal(err)
	}
	var generated struct {
		Configuration struct{ Schema json.RawMessage }
	}
	if err := json.Unmarshal(manifest, &generated); err != nil {
		t.Fatal(err)
	}
	for _, role := range []struct {
		name, local string
		concurrency int
	}{
		{"api", `{"max_concurrent_requests":2,"model":"wrong-model","body_tokens":256}`, 2},
		{"bulk", `{"max_concurrent_requests":16}`, 16},
		{"defaults", `{}`, 4},
	} {
		t.Run(role.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "configuration.json"), []byte(role.local), 0600); err != nil {
				t.Fatal(err)
			}
			runtime, err := runtimeConfiguration(generated.Configuration.Schema, filepath.Join(dir, "quivr-plugin.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.MaxConcurrentRequests != role.concurrency || runtime.Model != c.Model || runtime.BodyTokens != c.BodyTokens {
				t.Fatalf("runtime concurrency=%d, model=%q, body_tokens=%d", runtime.MaxConcurrentRequests, runtime.Model, runtime.BodyTokens)
			}
		})
	}
}
