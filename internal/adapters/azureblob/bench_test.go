package azureblob

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/adapters/internal/blobtest"
	"github.com/The-Vibe-Company/quivr/internal/adapters/s3"
	"github.com/The-Vibe-Company/quivr/internal/content"
)

type benchmarkStore interface {
	blobtest.Store
	PutVectorFile(context.Context, string, []byte) (content.Blob, error)
	ReadVectorFile(context.Context, content.Blob) ([]byte, error)
	Ready(context.Context) error
}

func BenchmarkObjectStorage(b *testing.B) {
	backend := os.Getenv("QUIVR_BLOB_BENCH")
	var store benchmarkStore
	switch backend {
	case "":
		b.Skip("set QUIVR_BLOB_BENCH to azurite, azureblob or s3")
	case "azurite":
		store, _ = startAzurite(b)
	case "azureblob":
		client, err := New(Config{
			Endpoint: os.Getenv("QUIVR_AZURE_BLOB_ENDPOINT"), Container: os.Getenv("QUIVR_AZURE_BLOB_CONTAINER"),
		})
		if err != nil {
			b.Fatal(err)
		}
		store = client
	case "s3":
		raw, err := os.ReadFile(os.Getenv("QUIVR_ADAPTER_CONFIG"))
		if err != nil {
			b.Fatal("S3 benchmark requires a readable QUIVR_ADAPTER_CONFIG fixture")
		}
		var cfg struct{ S3 s3.Config }
		if err := json.Unmarshal(raw, &cfg); err != nil {
			b.Fatal("invalid S3 benchmark fixture")
		}
		store = s3.New(cfg.S3)
	default:
		b.Fatal("unknown object storage benchmark backend")
	}
	if err := store.Ready(b.Context()); err != nil {
		b.Fatal("benchmark store unavailable")
	}

	for _, size := range []int{64 << 10, 256 << 10, 1 << 20, 8 << 20} {
		data := make([]byte, size)
		rand.Read(data)
		for _, workers := range []int{1, 16, 64} {
			for _, op := range []string{"put", "get", "range"} {
				b.Run(fmt.Sprintf("%s/%s/%dKiB/c%d", backend, op, size>>10, workers), func(b *testing.B) {
					benchmarkObjects(b, store, op, data, workers)
				})
			}
		}
	}
}

func benchmarkObjects(b *testing.B, store benchmarkStore, op string, data []byte, workers int) {
	const rangeBytes = 32 << 10
	var nonce [16]byte
	rand.Read(nonce[:])
	org := "storage-bench-" + hex.EncodeToString(nonce[:])
	prefix := content.Hash([]byte(org)) + "/"
	b.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		keys, err := store.ListPrefix(ctx, prefix)
		if err != nil {
			b.Error(err)
		}
		for _, key := range keys {
			if err := store.Delete(ctx, key); err != nil {
				b.Error(err)
			}
		}
	})

	var object content.Blob
	if op != "put" {
		var err error
		object, err = store.PutVectorFile(b.Context(), org, data)
		if err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(int64(len(data)))
	if op == "range" {
		b.SetBytes(rangeBytes)
	}
	times := make([]time.Duration, b.N)
	start := make(chan struct{})
	workers = min(workers, b.N)
	var ready, done sync.WaitGroup
	ready.Add(workers)
	done.Add(workers)
	for worker := range workers {
		go func() {
			defer done.Done()
			var payload []byte
			if op == "put" {
				payload = slices.Clone(data)
			}
			ready.Done()
			<-start
			for i := worker; i < b.N; i += workers {
				now := time.Now()
				var err error
				switch op {
				case "put":
					binary.LittleEndian.PutUint64(payload, uint64(i))
					_, err = store.PutVectorFile(b.Context(), org, payload)
				case "get":
					_, err = store.ReadVectorFile(b.Context(), object)
				case "range":
					err = consumeRange(b.Context(), store, object, rangeBytes)
				}
				times[i] = time.Since(now)
				if err != nil {
					b.Errorf("%s failed: %v", op, err)
					return
				}
			}
		}()
	}
	ready.Wait()
	b.ResetTimer()
	close(start)
	done.Wait()
	b.StopTimer()

	if !b.Failed() {
		slices.Sort(times)
		for _, percentile := range []int{50, 95, 99} {
			index := (len(times)*percentile+99)/100 - 1
			b.ReportMetric(float64(times[index].Microseconds())/1000, fmt.Sprintf("p%d-ms", percentile))
		}
	}
}

func consumeRange(ctx context.Context, store benchmarkStore, object content.Blob, count int64) error {
	stream, err := store.ReadRange(ctx, object.Key, object.Size/2, count)
	if err != nil {
		return err
	}
	defer stream.Close()
	read, err := io.Copy(io.Discard, stream)
	if err == nil && read != count {
		return io.ErrUnexpectedEOF
	}
	return err
}
