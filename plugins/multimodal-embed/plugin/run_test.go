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
		"model":"google/embeddinggemma-2","dimensions":768,"max_concurrent_requests":16,
		"max_tokens_per_segment":9000,"max_batch_tokens":12000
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
		batchTokens int
	}{
		{"api", `{"max_concurrent_requests":2,"model":"wrong-model","body_tokens":256}`, 2, 9000},
		{"bulk", `{"max_concurrent_requests":16,"max_batch_tokens":12000}`, 16, 12000},
		{"defaults", `{}`, 4, 9000},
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
			if runtime.MaxConcurrentRequests != role.concurrency || runtime.BatchTokens != role.batchTokens || runtime.Model != c.Model || runtime.BodyTokens != c.BodyTokens {
				t.Fatalf("runtime concurrency=%d, max_batch_tokens=%d, model=%q, body_tokens=%d", runtime.MaxConcurrentRequests, runtime.BatchTokens, runtime.Model, runtime.BodyTokens)
			}
		})
	}
	t.Run("null execution value", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "configuration.json"), []byte(`{"max_concurrent_requests":null}`), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := runtimeConfiguration(generated.Configuration.Schema, filepath.Join(dir, "quivr-plugin.yaml"))
		if err == nil || err.Error() != "local execution setting max_concurrent_requests must not be null" {
			t.Fatalf("expected an explicit null execution setting to be rejected, got %v", err)
		}
	})
}

func TestConfigureRejectsBatchWaitAtCallBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "configuration.json")
	raw := []byte(`{
		"format":"openai","base_url":"http://127.0.0.1:8081/v1","auth":"none",
		"model":"google/embeddinggemma-2","dimensions":768,
		"batch_wait_ms":100,"call_budget_ms":100
	}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	err := Run([]string{"configure", path}, []string{"multimodal-embed"})
	if err == nil || err.Error() != "batch_wait_ms must be less than call_budget_ms" {
		t.Fatalf("expected offline configure to reject equal batch wait and call budget, got %v", err)
	}
}
