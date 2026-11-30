package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"sync"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/corpus"
	"github.com/The-Vibe-Company/quivr/internal/publicerr"
	transport "github.com/The-Vibe-Company/quivr/internal/transport/generated"
)

// lookupConcurrency bounds the entries of one lookup read at the same time,
// so a full request costs about as much as a few single reads in parallel.
const lookupConcurrency = 8

// handleLookupRecords answers POST /v0/records/lookup: each entry runs the
// getRecord read and, when it names a Version, the getVersion read, with the
// caller's scope and principals, so an entry is answered exactly as those
// reads would answer it.
func (a *API) handleLookupRecords(w http.ResponseWriter, r *http.Request, scope corpus.Scope) {
	raw, ok := decodeRequest(w, r, a.schemas["RecordLookupRequest"])
	if !ok {
		return
	}
	var request transport.RecordLookupRequest
	b, err := json.Marshal(raw)
	if err == nil {
		err = json.Unmarshal(b, &request)
	}
	if err != nil {
		writeError(w, publicerr.InvalidSchema, nil)
		return
	}
	// A key that may not read Records or Versions is refused whole, as each
	// single read would refuse it, before any entry is attempted.
	if err := scope.Require(corpus.ActionContentRecord); err != nil {
		writeError(w, err, publicerr.ContentUnavailable)
		return
	}
	for _, entry := range request.Items {
		if entry.VersionId != nil {
			if err := scope.Require(corpus.ActionContentVersion); err != nil {
				writeError(w, err, publicerr.ContentUnavailable)
				return
			}
			break
		}
	}
	ctx := r.Context()
	items := make([]transport.RecordLookupItem, len(request.Items))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(lookupConcurrency, len(request.Items)) {
		wg.Go(func() {
			for i := range next {
				items[i] = a.recoveredLookupEntry(ctx, scope, i, request.Items[i])
			}
		})
	}
	for i := range request.Items {
		next <- i
	}
	close(next)
	wg.Wait()
	send(w, 200, transport.RecordLookupResult{Items: items})
}

// recoveredLookupEntry runs lookupEntry on a worker goroutine, where no
// net/http recovery applies: a panic answers that entry content_unavailable
// instead of crashing the process, and the worker goes on with the next entry.
func (a *API) recoveredLookupEntry(ctx context.Context, scope corpus.Scope, index int, entry transport.RecordLookupEntry) (item transport.RecordLookupItem) {
	defer func() {
		if r := recover(); r != nil {
			// Never log the panic value itself: it may quote Record
			// identifiers, content or credentials. Log only its type and stack.
			slog.ErrorContext(ctx, "record lookup entry panicked",
				"component", "lookup",
				"panic_type", fmt.Sprintf("%T", r),
				"stack", string(debug.Stack()),
			)
			item = a.lookupFailure(ctx, index, publicerr.ContentUnavailable)
		}
	}()
	return a.lookupEntry(ctx, scope, index, entry)
}

// lookupFailure answers one entry with err; its refusal is audited like the
// single read's.
func (a *API) lookupFailure(ctx context.Context, index int, err error) transport.RecordLookupItem {
	status, e := errorResponse(err, publicerr.ContentUnavailable)
	if auditErr := a.auditEmbeddedRefusal(ctx, status, e.Code); auditErr != nil {
		_, e = errorResponse(publicerr.StorageUnavailable, nil)
	}
	correlateError(ctx, &e)
	return transport.RecordLookupItem{Index: index, Error: &e}
}

// lookupEntry reads one entry.
func (a *API) lookupEntry(ctx context.Context, scope corpus.Scope, index int, entry transport.RecordLookupEntry) transport.RecordLookupItem {
	fail := func(err error) transport.RecordLookupItem { return a.lookupFailure(ctx, index, err) }
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	// The Version read runs beside the Record read, so an entry costs the
	// slower of the two instead of their sum. The Record answer still decides
	// first: a refused or absent Record cancels the Version read and its
	// result is never sent.
	type versionRead struct {
		version content.Version
		err     error
	}
	var versionDone chan versionRead
	versionCtx, cancelVersion := context.WithCancel(ctx)
	defer cancelVersion()
	if entry.VersionId != nil {
		versionDone = make(chan versionRead, 1)
		versionID := *entry.VersionId
		go func() {
			// No caller's recovery reaches this goroutine: a panic fails the entry.
			defer func() {
				if r := recover(); r != nil {
					slog.ErrorContext(ctx, "record lookup version read panicked",
						"component", "lookup",
						"panic_type", fmt.Sprintf("%T", r),
						"stack", string(debug.Stack()),
					)
					versionDone <- versionRead{err: publicerr.ContentUnavailable}
				}
			}()
			v, err := a.Content.Version(versionCtx, scope, entry.RecordId, versionID)
			versionDone <- versionRead{v, err}
		}()
	}
	record, err := a.Content.Record(ctx, scope, entry.RecordId)
	if err != nil {
		return fail(err)
	}
	wire := recordToTransport(record)
	item := transport.RecordLookupItem{Index: index, Record: &wire}
	if versionDone == nil {
		return item
	}
	read := <-versionDone
	version, err := read.version, read.err
	if err != nil {
		return fail(err)
	}
	v, err := versionToTransport(version)
	if err != nil {
		return fail(err)
	}
	item.Version = &v
	return item
}
