package uploads

import (
	"context"
	"errors"
	"log/slog"

	"github.com/The-Vibe-Company/quivr/internal/content"
)

// SmallAttachmentLimit bounds the bytes buffered for each direct write.
const SmallAttachmentLimit = 256 << 10

var (
	ErrAttachmentChanged = errors.New("attachment bytes changed")
	ErrDirectUnavailable = errors.New("direct attachment read unavailable")
	ErrDirectWrite       = errors.New("direct attachment write could not be verified")
)

// VerifiedStore publishes verified metadata, preserving the object key of
// any upload that already published the same Blob identity.
type VerifiedStore interface {
	Blob(context.Context, string, string) (Meta, error)
	RegisterVerified(context.Context, string, content.VerifiedBlob) (string, error)
}

// ImmutableWriter must acknowledge a checksum-validated create or fully
// verify the stored bytes when the outcome is ambiguous.
type ImmutableWriter interface {
	PutVerifiedAttachment(context.Context, content.VerifiedBlob, []byte) error
	Delete(context.Context, string) error
}

type VerifiedWriter struct {
	Store   VerifiedStore
	Objects ImmutableWriter
}

// WriteSmall validates bytes obtained by the engine before making them
// available to ingestion. The source callback is lazy so verified dedup skips
// I/O, and may fence the read and write together before metadata is registered.
func (w VerifiedWriter) WriteSmall(ctx context.Context, org string, req Request, withBytes func(context.Context, func([]byte) error) error) (string, error) {
	if !valid(req) || req.SizeBytes > SmallAttachmentLimit {
		return "", ErrInvalid
	}
	id := content.StableID("blob", org, req.SHA256, req.MediaType)
	existing, err := w.Store.Blob(ctx, org, id)
	switch {
	case err == nil && existing.SizeBytes == req.SizeBytes:
		return id, nil
	case err != nil && !errors.Is(err, ErrNotFound):
		return "", err
	}

	verified := content.VerifiedBlob{
		ID: id, MediaType: req.MediaType,
		Blob: content.Blob{Key: content.Hash([]byte(org)) + "/attachments/" + id, SHA256: req.SHA256, Size: req.SizeBytes},
	}
	if err := withBytes(ctx, func(data []byte) error {
		if int64(len(data)) != req.SizeBytes || content.Hash(data) != req.SHA256 {
			return ErrAttachmentChanged
		}
		if err := w.Objects.PutVerifiedAttachment(ctx, verified, data); err != nil {
			return errors.Join(ErrDirectWrite, err)
		}
		return nil
	}); err != nil {
		return "", err
	}
	// Complete publication after a verified write even if the caller stopped,
	// as confirmation does for a staged upload.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	objectKey, err := w.Store.RegisterVerified(settle, org, verified)
	if err != nil {
		return "", err
	}
	// A staged upload can publish while the direct PUT is in flight. Once
	// publication returns the winning key, every later registration retains
	// that key. The unused direct key is safe to remove.
	if objectKey != verified.Blob.Key {
		if err := w.Objects.Delete(settle, verified.Blob.Key); err != nil {
			slog.WarnContext(settle, "could not delete an unused direct attachment", "event", "quivr.uploads.direct_cleanup_failed")
		}
	}
	return id, nil
}
