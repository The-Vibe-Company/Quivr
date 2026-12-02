package app

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/The-Vibe-Company/quivr/internal/adapters/azureblob"
	s3store "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
)

func TestObjectStorageConfigSelectsBackend(t *testing.T) {
	t.Setenv("AZURE_CLIENT_ID", "00000000-0000-0000-0000-000000000001")
	t.Setenv("AZURE_TENANT_ID", "00000000-0000-0000-0000-000000000002")
	t.Setenv("AZURE_FEDERATED_TOKEN_FILE", t.TempDir()+"/token")

	for _, tt := range []struct {
		name, config, errorField string
		want                     objectStore
	}{
		{"default", `{"s3":{"endpoint":"http://localhost:8333","bucket":"objects","access_key":"fixture","secret_key":"fixture"}}`, "", &s3store.Store{}},
		{"explicit s3", `{"storage_backend":"s3"}`, "s3.endpoint", nil},
		{"azure", `{"storage_backend":"azureblob","azure_blob":{"endpoint":"https://example.blob.core.windows.net","container":"objects"}}`, "", &azureblob.Store{}},
		{"unsafe azure endpoint", `{"storage_backend":"azureblob","azure_blob":{"endpoint":"http://example.invalid","container":"objects"}}`, "azure_blob", nil},
		{"unknown", `{"storage_backend":"other"}`, "storage_backend", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			if err := json.Unmarshal([]byte(tt.config), &cfg); err != nil {
				t.Fatal(err)
			}
			got, err := cfg.newObjectStore()
			if tt.errorField != "" {
				var config *configError
				if !errors.As(err, &config) || config.field != tt.errorField {
					t.Fatalf("wanted config error on %s, got %v", tt.errorField, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch tt.want.(type) {
			case *s3store.Store:
				if _, ok := got.(*s3store.Store); !ok {
					t.Fatalf("expected S3, got %T", got)
				}
			case *azureblob.Store:
				if _, ok := got.(*azureblob.Store); !ok {
					t.Fatalf("expected Azure Blob, got %T", got)
				}
			}
		})
	}
}
