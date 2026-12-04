package plugin

import (
	"context"
	"io"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

type preparedArchive struct {
	reader *archiveReader
	member *bufferedMember
	offset int64
	err    error
}

type archivePreparation struct {
	cancel context.CancelFunc
	ready  chan struct{}
	result chan preparedArchive
	cold   bool
}

func (s *archiveSession) preparing() bool {
	if s.prepare == nil {
		return false
	}
	select {
	case <-s.prepare.ready:
		return false
	default:
		return true
	}
}

func (s *archiveSession) preparePage(ctx context.Context, store *storage, obj object, cold bool) {
	owner, cancel := context.WithCancel(context.WithoutCancel(ctx))
	job := &archivePreparation{cancel: cancel, ready: make(chan struct{}), result: make(chan preparedArchive), cold: cold}
	s.prepare = job
	s.retain()
	reader, offset := s.reader, s.cursor.MemberOffset
	s.reader = nil
	go job.run(owner, store, obj, reader, offset)
}

func (job *archivePreparation) run(owner context.Context, store *storage, obj object, r *archiveReader, offset int64) {
	work, cancel := context.WithTimeout(owner, streamIdleTTL)
	defer cancel()
	result := preparedArchive{offset: offset}
	defer func() {
		// The job owns the decoder until the session receives it. Reset,
		// eviction and shutdown can cancel an unclaimed result.
		close(job.ready)
		select {
		case job.result <- result:
			if result.reader != nil {
				return
			}
		case <-owner.Done():
		}
		if r != nil {
			_ = r.close()
		}
	}()
	if job.cold {
		r, result.err = openArchive(work, store, obj)
		if result.err != nil {
			return
		}
	}
	stop := context.AfterFunc(work, r.cancel)
	if job.cold {
		result.err = seekArchive(work, r, offset)
		if result.err != nil {
			stop()
			result.err = archiveError(result.err)
			return
		}
	}
	if result.err == nil {
		result.member, result.offset, result.err = r.nextMatching(work, store.cfg, offset)
	}
	if !stop() {
		result.err = work.Err()
	}
	cancel()
	if result.err == nil || result.err == io.EOF {
		result.reader = r
	}
}

func (job *archivePreparation) await(ctx context.Context) (preparedArchive, error) {
	if !job.cold {
		select {
		case result := <-job.result:
			return result, nil
		case <-ctx.Done():
			return preparedArchive{}, archiveError(ctx.Err())
		}
	}
	// Give cheap seeks a chance to finish in this call. Reserve at least
	// half the remaining budget to return the typed warming response.
	wait := 100 * time.Millisecond
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case result := <-job.result:
		return result, nil
	case <-ctx.Done():
		return preparedArchive{}, archiveError(ctx.Err())
	case <-timer.C:
		return preparedArchive{}, quivrplugin.TransientError("archive_warming", "the archive stream is seeking to its checkpoint").WithRetryAfter(time.Second)
	}
}

type cancellableArchiveRead struct {
	ctx context.Context
	r   io.Reader
}

func (r cancellableArchiveRead) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func seekArchive(ctx context.Context, r *archiveReader, offset int64) error {
	for i := int64(0); i < offset; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, err := r.next()
		if err != nil {
			return err
		}
		_, err = io.Copy(io.Discard, cancellableArchiveRead{ctx, m.body})
		_ = m.close()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (r *archiveReader) nextMatching(ctx context.Context, c archiveConfig, offset int64) (*bufferedMember, int64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, offset, err
		}
		m, err := r.next()
		if err != nil {
			return nil, offset, err
		}
		if !m.regular || !c.members.MatchString(m.name) {
			_, err := io.Copy(io.Discard, cancellableArchiveRead{ctx, m.body})
			_ = m.close()
			if err != nil {
				return nil, offset, err
			}
			offset++
			continue
		}
		if m.size == 0 {
			_ = m.close()
			return nil, offset, quivrplugin.SourceError("empty_member", "matched member is empty; exclude it with member_pattern")
		}
		if m.size < 0 || m.size > maxMemberBytes {
			_ = m.close()
			return nil, offset, quivrplugin.SourceError("member_too_large", "matched members must contain 1 to 25 MiB")
		}
		data, err := io.ReadAll(io.LimitReader(m.body, maxMemberBytes+1))
		_ = m.close()
		if err != nil {
			return nil, offset, err
		}
		if int64(len(data)) != m.size {
			return nil, offset, quivrplugin.SourceError("member_size_mismatch", "member bytes do not match the archive header")
		}
		return &bufferedMember{member: m, offset: offset, data: data}, offset, nil
	}
}
