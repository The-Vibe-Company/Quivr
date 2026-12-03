// Package uploads owns presigned transfer sessions and verified Blob identity.
package uploads

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
)

// MaxUploadBytes bounds a single presigned transfer expectation.
const MaxUploadBytes = 1 << 30

// settleTimeout bounds the state writes that end a verification after its
// caller is gone.
const settleTimeout = 10 * time.Second

var (
	ErrConflict = publicerr.IdempotencyConflict
	ErrNotFound = publicerr.NotFound
	// ErrInvalid refuses an upload request the service cannot accept, after
	// the request schema accepted it.
	ErrInvalid = publicerr.InvalidInput
	// ErrVerificationMismatch distinguishes altered bytes from a temporary
	// transfer-verification failure. It never reaches a client: the session
	// reports verification_failed instead.
	ErrVerificationMismatch = errors.New("verified_bytes_mismatch")
)

// Request is the client's expectation for the bytes about to be transferred.
type Request struct {
	Key       string
	SizeBytes int64
	SHA256    string
	MediaType string
}

// Meta is the durable upload session state.
type Meta struct {
	ID        string
	State     string
	SHA256    string
	SizeBytes int64
	MediaType string
	ObjectKey string
	BlobID    string
	ErrorCode string
	ExpiresAt time.Time
}

// Session is the public view of an upload session.
type Session struct {
	ID            string
	State         string
	SHA256        string
	SizeBytes     int64
	MediaType     string
	UploadURL     string
	UploadHeaders map[string]string
	ExpiresAt     time.Time
	BlobID        string
	ErrorCode     string
}

// BlobInfo is the public view of a verified Blob.
type BlobInfo struct {
	ID        string
	SizeBytes int64
	SHA256    string
	MediaType string
}

// Store persists upload sessions and verified Blob identities.
type Store interface {
	Create(context.Context, string, string, Request, string, time.Time) (Meta, bool, error)
	Get(context.Context, string, string) (Meta, error)
	SetState(context.Context, string, string, string, string) (Meta, error)
	SaveVerified(context.Context, string, string, string) (Meta, error)
	Blob(context.Context, string, string) (Meta, error)
}

// Transfer issues presigned capabilities and verifies transferred bytes.
type Transfer interface {
	PresignPut(context.Context, string, int64, string, string, time.Duration) (string, map[string]string, error)
	Verify(ctx context.Context, objectKey string, size int64, sha256, mediaType string) error
}

// uploadPresence is implemented by transfers with immutable staged uploads.
type uploadPresence interface {
	HasUpload(ctx context.Context, objectKey string) (bool, error)
}

// Service applies validation, verification and the upload state machine.
type Service struct {
	Store    Store
	Transfer Transfer
	TTL      time.Duration
	Now      func() time.Time
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s Service) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return 15 * time.Minute
}

func valid(req Request) bool {
	if req.Key == "" || req.SizeBytes < 1 || req.SizeBytes > MaxUploadBytes || req.MediaType == "" || !utf8.ValidString(req.MediaType) {
		return false
	}
	if len(req.SHA256) != 64 {
		return false
	}
	for _, c := range req.SHA256 {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Create issues or replays an upload session for the request identity.
func (s Service) Create(ctx context.Context, org string, req Request) (Session, error) {
	if !valid(req) {
		return Session{}, ErrInvalid
	}
	meta, _, err := s.create(ctx, org, req)
	if err != nil {
		return Session{}, err
	}
	return s.session(ctx, meta)
}

func (s Service) create(ctx context.Context, org string, req Request) (Meta, bool, error) {
	id := content.StableID("upload", org, req.Key)
	objectKey := content.Hash([]byte(org)) + "/uploads/" + id
	return s.Store.Create(ctx, org, id, req, objectKey, s.now().Add(s.ttl()))
}

// Grant is Create for bytes collected on the Organization's behalf, such as
// a connector attachment a plugin uploads: when a verified Blob with the same
// identity (SHA-256 and media type) already exists, it answers that Blob as a
// verified session and issues no upload. Otherwise it issues an upload
// session scoped to one object. Confirm verifies the transferred object
// against the session expectation before publishing it as a Blob.
func (s Service) Grant(ctx context.Context, org string, req Request) (Session, error) {
	if !valid(req) {
		return Session{}, ErrInvalid
	}
	blobID := content.StableID("blob", org, req.SHA256, req.MediaType)
	existing, err := s.Store.Blob(ctx, org, blobID)
	switch {
	case err == nil && existing.SizeBytes == req.SizeBytes:
		return Session{State: "verified", SHA256: req.SHA256, SizeBytes: req.SizeBytes, MediaType: req.MediaType, BlobID: blobID}, nil
	case err != nil && !errors.Is(err, ErrNotFound):
		return Session{}, err
	}
	meta, fresh, err := s.create(ctx, org, req)
	if err != nil {
		return Session{}, err
	}
	if !fresh && meta.State == "awaiting_upload" {
		if presence, ok := s.Transfer.(uploadPresence); ok {
			if s.now().After(meta.ExpiresAt) {
				return s.setState(ctx, org, meta.ID, "expired", "upload_expired")
			}
			present, err := presence.HasUpload(ctx, meta.ObjectKey)
			if err != nil {
				return Session{}, err
			}
			if present {
				// The immutable upload is the in-flight marker. Return
				// a confirmation-only grant without another database write.
				meta.State = "verifying"
			}
		}
	}
	return s.session(ctx, meta)
}

// Confirm starts or observes checksum and size verification.
func (s Service) Confirm(ctx context.Context, org, id string) (Session, error) {
	return s.confirm(ctx, org, id, true)
}

// ConfirmGrant verifies a connector upload inline. The connector only needs
// the durable outcome, so there is no separate verifying transition.
func (s Service) ConfirmGrant(ctx context.Context, org, id string) (Session, error) {
	return s.confirm(ctx, org, id, false)
}

func (s Service) confirm(ctx context.Context, org, id string, markVerifying bool) (Session, error) {
	meta, err := s.Store.Get(ctx, org, id)
	if err != nil {
		return Session{}, err
	}
	if meta.State == "verified" || meta.State == "rejected" {
		return s.session(ctx, meta)
	}
	if meta.State == "expired" || s.now().After(meta.ExpiresAt) {
		return s.setState(ctx, org, id, "expired", "upload_expired")
	}
	if markVerifying {
		meta, err = s.Store.SetState(ctx, org, id, "verifying", "")
		if err != nil {
			return Session{}, err
		}
		if meta.State != "verifying" {
			return s.session(ctx, meta)
		}
	}
	err = s.Transfer.Verify(ctx, meta.ObjectKey, meta.SizeBytes, meta.SHA256, meta.MediaType)
	// Settle even after a caller cancels, with a deadline measured from the
	// end of the storage operation.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	switch {
	case errors.Is(err, ErrVerificationMismatch):
		return s.setState(settle, org, id, "rejected", "verification_failed")
	case err != nil:
		return s.setState(settle, org, id, "awaiting_upload", "verification_unavailable")
	}
	blobID := content.StableID("blob", org, meta.SHA256, meta.MediaType)
	meta, err = s.Store.SaveVerified(settle, org, id, blobID)
	if err != nil {
		return Session{}, err
	}
	return s.session(settle, meta)
}

func (s Service) setState(ctx context.Context, org, id, state, code string) (Session, error) {
	meta, err := s.Store.SetState(ctx, org, id, state, code)
	if err != nil {
		return Session{}, err
	}
	return s.session(ctx, meta)
}

// Get observes a session independently of verification.
func (s Service) Get(ctx context.Context, org, id string) (Session, error) {
	meta, err := s.Store.Get(ctx, org, id)
	if err != nil {
		return Session{}, err
	}
	if (meta.State == "awaiting_upload" || meta.State == "verifying") && s.now().After(meta.ExpiresAt) {
		return s.setState(ctx, org, id, "expired", "upload_expired")
	}
	return s.session(ctx, meta)
}

// Blob reads verified Blob metadata within the Organization scope.
func (s Service) Blob(ctx context.Context, org, id string) (BlobInfo, error) {
	meta, err := s.Store.Blob(ctx, org, id)
	if err != nil {
		return BlobInfo{}, err
	}
	return BlobInfo{ID: id, SizeBytes: meta.SizeBytes, SHA256: meta.SHA256, MediaType: meta.MediaType}, nil
}

func (s Service) session(ctx context.Context, meta Meta) (Session, error) {
	out := Session{ID: meta.ID, State: meta.State, SHA256: meta.SHA256, SizeBytes: meta.SizeBytes, MediaType: meta.MediaType, ExpiresAt: meta.ExpiresAt, BlobID: meta.BlobID, ErrorCode: meta.ErrorCode}
	if meta.State != "awaiting_upload" {
		return out, nil
	}
	url, headers, err := s.Transfer.PresignPut(ctx, meta.ObjectKey, meta.SizeBytes, meta.SHA256, meta.MediaType, time.Until(meta.ExpiresAt))
	if err != nil {
		return Session{}, err
	}
	out.UploadURL, out.UploadHeaders = url, headers
	return out, nil
}
