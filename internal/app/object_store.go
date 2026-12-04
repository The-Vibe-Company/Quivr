package app

import (
	"context"

	"github.com/The-Vibe-Company/quivr/internal/adapters/azureblob"
	s3store "github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/normalization"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/telemetry"
	"github.com/The-Vibe-Company/quivr/internal/uploads"
)

type objectStore interface {
	content.Blobs
	content.ObjectStreamer
	uploads.Transfer
	uploads.ImmutableWriter
	normalization.Signer
	retrieval.ThumbnailReader
	PutVectorFile(context.Context, string, []byte) (content.Blob, error)
	ReadVectorFile(context.Context, content.Blob) ([]byte, error)
	SetMetrics(*telemetry.DependencyMetrics)
	Ready(context.Context) error
	Bootstrap(context.Context) error
}

func (cfg Config) usesS3() bool {
	return cfg.StorageBackend == "" || cfg.StorageBackend == "s3"
}

func (cfg Config) newObjectStore() (objectStore, error) {
	switch cfg.StorageBackend {
	case "", "s3":
		for _, required := range []struct{ field, value string }{
			{"s3.endpoint", cfg.S3.Endpoint}, {"s3.bucket", cfg.S3.Bucket},
			{"s3.access_key", cfg.S3.AccessKey}, {"s3.secret_key", cfg.S3.SecretKey},
		} {
			if required.value == "" {
				return nil, badConfig(configMissing, required.field, "required setting is missing")
			}
		}
		store, err := s3store.NewWithTLS(cfg.S3, cfg.TLS.S3)
		if err != nil {
			return nil, invalidConfig("s3", "invalid object storage settings", err)
		}
		return store, nil
	case "azureblob":
		store, err := azureblob.New(cfg.AzureBlob)
		if err != nil {
			return nil, invalidConfig("azure_blob", "invalid object storage settings", err)
		}
		return store, nil
	default:
		return nil, badConfig(configInvalid, "storage_backend", "storage_backend must be s3 or azureblob")
	}
}
