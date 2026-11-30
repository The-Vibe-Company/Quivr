package weaviate

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/The-Vibe-Company/quivr/internal/content"
	"github.com/The-Vibe-Company/quivr/internal/retrieval"
	"github.com/The-Vibe-Company/quivr/internal/workqueue"
)

// Bounds of the bulk publication window. Bulk ingestion publishes one
// document per worker; concurrent workers targeting the same tenant of one
// generation share a PublishDocuments call instead of a lookup and an insert
// each.
const (
	publishCoalesceDocs = 64
	publishCoalesceWait = 15 * time.Millisecond
)

// publishKey routes documents to one tenant of one generation, the scope one
// PublishDocuments call covers.
type publishKey struct {
	org, corpusID, generation, collection string
}

type publishWaiter struct {
	ctx context.Context
	doc retrieval.DocumentProjection
	// done receives the document's own result exactly once.
	done chan error
	// included is set when the flush took the document; a waiter that
	// leaves afterwards releases its share of the flush context.
	included bool
	left     bool
}

type publishBatch struct {
	key     publishKey
	g       content.Generation
	waiters []*publishWaiter
	timer   *time.Timer
	// active counts the included waiters still waiting; cancel ends the
	// flush once none is.
	active int
	cancel context.CancelFunc
}

// publishCoalescer gathers bulk-class Publish calls of one tenant for at most
// wait, or until docs documents wait, then publishes them in one
// PublishDocuments call. Each caller returns only once its own document is
// written or has failed, so a caller's commit still follows its projection.
// A failed batch is bisected until the failure is attributed to the documents
// that cause it; a lone document takes the per-document path, so its error is
// the one Publish would return.
type publishCoalescer struct {
	store *Store
	docs  int
	wait  time.Duration

	mu     sync.Mutex
	open   map[publishKey]*publishBatch
	closed bool
	// flushes tracks every batch from creation until its result is
	// delivered, so close waits for timers and flushes alike.
	flushes sync.WaitGroup
}

func newPublishCoalescer(s *Store, docs int, wait time.Duration) *publishCoalescer {
	return &publishCoalescer{store: s, docs: docs, wait: wait, open: map[publishKey]*publishBatch{}}
}

// coalesces reports whether a Publish under ctx joins a window. Live work
// never waits for siblings.
func (c *publishCoalescer) coalesces(ctx context.Context) bool {
	return c != nil && c.docs > 1 && workqueue.Class(ctx) == workqueue.Bulk
}

// publish waits for doc's own result in the tenant's open window, or opens
// one. It returns ctx's error as soon as ctx ends; siblings are unaffected.
func (c *publishCoalescer) publish(ctx context.Context, g content.Generation, org, corpusID string, doc retrieval.DocumentProjection) error {
	key := publishKey{org: org, corpusID: corpusID, generation: g.ID, collection: g.Collection}
	w := &publishWaiter{ctx: ctx, doc: doc, done: make(chan error, 1)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.store.publishDirect(ctx, g, org, corpusID, doc.Namespace, doc.Version, doc.Segmentation)
	}
	b := c.open[key]
	if b != nil && !reflect.DeepEqual(b.g, g) {
		// Another description of the generation: never mix them in one call.
		c.mu.Unlock()
		return c.store.publishDirect(ctx, g, org, corpusID, doc.Namespace, doc.Version, doc.Segmentation)
	}
	if b == nil {
		b = &publishBatch{key: key, g: g}
		c.open[key] = b
		c.flushes.Add(1)
		b.timer = time.AfterFunc(c.wait, func() { c.expire(b) })
	}
	b.waiters = append(b.waiters, w)
	if len(b.waiters) >= c.docs && c.take(b) {
		go c.flush(b)
	}
	c.mu.Unlock()
	select {
	case err := <-w.done:
		return err
	case <-ctx.Done():
		c.leave(b, w)
		return ctx.Err()
	}
}

// take removes b from the open windows; it reports false when a flush has
// already taken it. c.mu is held.
func (c *publishCoalescer) take(b *publishBatch) bool {
	if c.open[b.key] != b {
		return false
	}
	delete(c.open, b.key)
	b.timer.Stop()
	return true
}

func (c *publishCoalescer) expire(b *publishBatch) {
	c.mu.Lock()
	taken := c.take(b)
	c.mu.Unlock()
	if taken {
		c.flush(b)
	}
}

func (c *publishCoalescer) leave(b *publishBatch, w *publishWaiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.left = true
	if !w.included {
		return
	}
	b.active--
	if b.active == 0 && b.cancel != nil {
		b.cancel()
	}
}

// flush publishes the documents whose callers still wait, under a context
// that outlives any single caller: it keeps the first caller's values (tenant
// routing, work class, trace), ends at the latest caller deadline and is
// cancelled once every caller has left.
func (c *publishCoalescer) flush(b *publishBatch) {
	defer c.flushes.Done()
	c.mu.Lock()
	var waiters []*publishWaiter
	var latest time.Time
	bounded := true
	for _, w := range b.waiters {
		if w.left || w.ctx.Err() != nil {
			continue
		}
		w.included = true
		waiters = append(waiters, w)
		if d, ok := w.ctx.Deadline(); !ok {
			bounded = false
		} else if d.After(latest) {
			latest = d
		}
	}
	if len(waiters) == 0 {
		c.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(waiters[0].ctx))
	if bounded {
		ctx, cancel = withDeadline(ctx, cancel, latest)
	}
	b.active, b.cancel = len(waiters), cancel
	c.mu.Unlock()
	defer cancel()

	docs := make([]retrieval.DocumentProjection, len(waiters))
	for i, w := range waiters {
		docs[i] = w.doc
	}
	errs := make([]error, len(docs))
	c.publishGroup(ctx, b.g, b.key.org, b.key.corpusID, docs, errs)
	for i, w := range waiters {
		w.done <- errs[i]
	}
}

func withDeadline(parent context.Context, cancelParent context.CancelFunc, deadline time.Time) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithDeadline(parent, deadline)
	return ctx, func() { cancel(); cancelParent() }
}

// publishGroup publishes docs together and, when the call fails for a reason
// other than ctx ending or Weaviate being unreachable, publishes each half again so one failing document
// cannot fail or hide behind its siblings. Publication is idempotent: a
// document a failed call already wrote is verified as a replay.
func (c *publishCoalescer) publishGroup(ctx context.Context, g content.Generation, org, corpusID string, docs []retrieval.DocumentProjection, errs []error) {
	if len(docs) == 1 {
		d := docs[0]
		errs[0] = c.store.publishDirect(ctx, g, org, corpusID, d.Namespace, d.Version, d.Segmentation)
		return
	}
	err := c.store.PublishDocuments(ctx, g, org, corpusID, docs)
	if err == nil {
		return
	}
	if ctx.Err() != nil || sharedFailure(err) {
		for i := range errs {
			errs[i] = err
		}
		return
	}
	mid := len(docs) / 2
	c.publishGroup(ctx, g, org, corpusID, docs[:mid], errs[:mid])
	c.publishGroup(ctx, g, org, corpusID, docs[mid:], errs[mid:])
}

// sharedFailure reports errors no document causes: an unreachable or
// overloaded Weaviate fails every document alike, and bisecting would only
// multiply calls against it.
func sharedFailure(err error) bool {
	return errors.Is(err, retrieval.ErrUnavailable)
}

// close flushes every open window now and waits until each caller has its
// result. Later Publish calls take the per-document path.
func (c *publishCoalescer) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	var pending []*publishBatch
	for _, b := range c.open {
		if c.take(b) {
			pending = append(pending, b)
		}
	}
	c.mu.Unlock()
	for _, b := range pending {
		go c.flush(b)
	}
	c.flushes.Wait()
}
