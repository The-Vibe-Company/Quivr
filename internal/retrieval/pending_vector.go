package retrieval

import (
	"context"
	"sync"
)

// PendingVector is a query vector that is still being encoded. A projection
// that accepts one (see PendingVectorProjection) starts the work that does not
// need the vector, such as the keyword leg of a hybrid search and the
// visibility reads, while the encoder runs, and waits for the vector only
// where the vector index is queried.
type PendingVector struct {
	done   chan struct{}
	vector []float32
	err    error
}

// NewPendingVector returns an unresolved vector and the function that
// resolves it, once. Resolving it again changes nothing.
func NewPendingVector() (*PendingVector, func([]float32, error)) {
	p := &PendingVector{done: make(chan struct{})}
	var once sync.Once
	return p, func(vector []float32, err error) {
		once.Do(func() {
			p.vector, p.err = vector, err
			close(p.done)
		})
	}
}

// Wait returns the vector, or the error its encoding failed with. It returns
// ErrUnavailable when ctx ends first.
func (p *PendingVector) Wait(ctx context.Context) ([]float32, error) {
	select {
	case <-p.done:
		return p.vector, p.err
	default:
	}
	select {
	case <-p.done:
		return p.vector, p.err
	case <-ctx.Done():
		return nil, ErrUnavailable
	}
}

// QueryVector is the vector a projection ranks by: Vector when set, else the
// pending vector once it resolves. A request with neither has none, as a
// keyword search does.
func (r Request) QueryVector(ctx context.Context) ([]float32, error) {
	if r.Vector != nil || r.Pending == nil {
		return r.Vector, nil
	}
	return r.Pending.Wait(ctx)
}

// PendingVectorProjection is an optional Projection capability: Search reads a
// Request's vector through QueryVector, so a Request may carry Pending instead
// of Vector. A Projection without it always receives the encoded Vector.
type PendingVectorProjection interface {
	AcceptsPendingVector() bool
}
