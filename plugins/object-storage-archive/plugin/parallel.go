package plugin

import (
	"context"
	"sync"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// A window of consecutive archive keys advances as one engine page. Completed
// streams stay in the window until its last stream finishes, so discovery
// cannot leave a gap in the listing cursor and checkpoint size stays bounded.
type parallelCheckpoint struct {
	Version     int          `json:"parallel_version"`
	After       string       `json:"after"`
	MembersDone int64        `json:"members_done"`
	Archives    []checkpoint `json:"archives,omitempty"`
}

func decodeParallelCheckpoint(req *quivrplugin.FetchRequest, c archiveConfig) (parallelCheckpoint, error) {
	var state parallelCheckpoint
	invalid := quivrplugin.SourceError("invalid_checkpoint", "archive checkpoint is invalid")
	if err := req.DecodeCheckpoint(&state); err != nil {
		return state, invalid
	}
	if state.Version == 0 {
		old, err := decodeCheckpoint(req, c)
		if err != nil {
			return state, err
		}
		state = parallelCheckpoint{Version: 1, MembersDone: old.MembersDone}
		if old.Archive != "" {
			if old.Complete {
				state.After = old.Archive
			} else {
				state.Archives = []checkpoint{old}
			}
		}
	}
	if state.Version != 1 || state.MembersDone < 0 || len(state.Archives) > c.ArchiveConcurrency ||
		(state.After != "" && !validArchiveKey(state.After, c)) {
		return state, invalid
	}
	after := state.After
	for _, archive := range state.Archives {
		if archive.Archive <= after || !validCheckpoint(archive, c) {
			return state, invalid
		}
		after = archive.Archive
	}
	return state, nil
}

func (a *ArchiveConnector) fetchParallel(ctx context.Context, req *quivrplugin.FetchRequest, store *storage, key string) (*quivrplugin.Page, error) {
	c := store.cfg
	state, err := decodeParallelCheckpoint(req, c)
	if err != nil {
		return nil, err
	}
	if len(state.Archives) == 0 {
		archives, err := store.archivesAfter(ctx, state.After, c.ArchiveConcurrency)
		if err != nil {
			return nil, err
		}
		for _, obj := range archives {
			state.Archives = append(state.Archives, checkpoint{Archive: obj.Key, ETag: obj.ETag, ObjectSize: obj.Size})
		}
	}

	readCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	results := make([]*archivePage, len(state.Archives))
	var streams sync.WaitGroup
	for i, cp := range state.Archives {
		if cp.Complete {
			continue
		}
		streams.Go(func() {
			page, err := a.fetchPage(readCtx, store, key, cp, false)
			if err != nil {
				cancel(err)
				return
			}
			results[i] = page
		})
	}
	streams.Wait()
	if err := context.Cause(readCtx); err != nil {
		return nil, archiveError(err)
	}

	page := &quivrplugin.Page{More: len(state.Archives) > 0, AllowRepeatedRecordKeys: true}
	var detail []map[string]any
	var pageBytes int64
	active := 0
	complete := true
	for i, part := range results {
		cp := state.Archives[i]
		if part != nil {
			next := part.end
			state.MembersDone += next.ArchiveMembersDone - cp.ArchiveMembersDone
			state.Archives[i] = next
			cp = next
			page.Items = append(page.Items, part.Items...)
			page.Reads += part.Reads
			pageBytes += part.bytes
			active++
		}
		detail = append(detail, map[string]any{
			"archive": cp.Archive, "member_offset": cp.MemberOffset,
			"archive_members_done": cp.ArchiveMembersDone, "archive_complete": cp.Complete,
		})
		complete = complete && cp.Complete
	}
	if complete && len(state.Archives) != 0 {
		state.After = state.Archives[len(state.Archives)-1].Archive
		state.Archives = nil
	}
	var left any
	if c.MembersTotal != nil {
		left = max(int64(0), *c.MembersTotal-state.MembersDone)
	}
	page.SubmissionConcurrency = min(32, c.Concurrency*max(1, active))
	page.Checkpoint = state
	page.Diagnostics = map[string]any{
		"archives": detail, "members_done": state.MembersDone, "members_left": left,
		"page_items": len(page.Items), "page_bytes": pageBytes,
	}
	return page, nil
}
