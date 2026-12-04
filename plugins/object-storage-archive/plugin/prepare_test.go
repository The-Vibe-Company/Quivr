package plugin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

func TestColdTarResumeAcrossReplicas(t *testing.T) {
	const offset = 64
	var archive bytes.Buffer
	gz, err := gzip.NewWriterLevel(&archive, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(gz)
	body := bytes.Repeat([]byte("x"), 16<<10)
	var cuts []int
	for i := range offset + 2 {
		name := fmt.Sprintf("%03d.xml", i)
		if i < 2 {
			name = fmt.Sprintf("%03d.txt", i)
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
		if i == 0 || i == offset {
			if err := gz.Flush(); err != nil {
				t.Fatal(err)
			}
			cuts = append(cuts, archive.Len())
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	// Storage stalls inside the prefix until all three cold calls have
	// returned. The tail also stalls before the first member of the next page.
	prefix, tail := make(chan struct{}), make(chan struct{})
	var gets atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-Match") != `"immutable"` {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.Header().Set("ETag", `"immutable"`)
		w.Header().Set("Content-Length", fmt.Sprint(archive.Len()))
		if r.Method == http.MethodHead {
			return
		}
		gets.Add(1)
		start := 0
		for i, gate := range []chan struct{}{prefix, tail} {
			if _, err := w.Write(archive.Bytes()[start:cuts[i]]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			start = cuts[i]
		}
		_, _ = w.Write(archive.Bytes()[start:])
	}))
	t.Cleanup(server.Close)
	cp := checkpoint{Archive: "inbox/2026.tar.gz", ETag: `"immutable"`, ObjectSize: int64(archive.Len()),
		MemberOffset: offset, MembersDone: offset - 2, ArchiveMembersDone: offset - 2}
	req := fetchRequest(t, server.URL, cp, `,"batch_size":1,"member_pattern":"*.xml"`)
	replicas := [3]*ArchiveConnector{NewArchiveConnector(), NewArchiveConnector(), NewArchiveConnector()}
	for _, source := range replicas {
		t.Cleanup(source.Close)
	}
	for i, source := range replicas {
		call, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		page, err := source.Fetch(call, req)
		cancel()
		var transient *quivrplugin.Error
		if page != nil || !errors.As(err, &transient) || transient.Code != "archive_warming" || transient.Class != quivrplugin.ClassTransient || transient.RetryAfter != time.Second {
			t.Fatalf("replica %d cold call at offset %d: page %+v, err %v, want archive_warming with a one-second retry", i, offset, page, err)
		}
	}
	close(prefix)

	fetch := func(t *testing.T, source *ArchiveConnector, req *quivrplugin.FetchRequest, wantOffset int, wantPosition string) *quivrplugin.Page {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for {
			page, err := source.Fetch(ctx, req)
			var transient *quivrplugin.Error
			if errors.As(err, &transient) && transient.Code == "archive_warming" && ctx.Err() == nil {
				continue
			}
			wantKey := fmt.Sprintf("%03d.xml", wantOffset)
			if err != nil || page == nil || len(page.Items) != 1 || page.Items[0].RecordKey != wantKey || page.Items[0].SourcePosition != wantPosition {
				t.Fatalf("resume at offset %d: page %+v, err %v, want %s at position %s", wantOffset, page, err, wantKey, wantPosition)
			}
			var ref memberRef
			next, ok := page.Checkpoint.(checkpoint)
			if err := json.Unmarshal([]byte(page.Items[0].Attachments[0].Ref), &ref); err != nil || ref.Offset != int64(wantOffset) ||
				!ok || next.MemberOffset != int64(wantOffset+1) {
				t.Fatalf("resume advanced the wrong offset: ref %+v, checkpoint %+v, err %v", ref, page.Checkpoint, err)
			}
			return page
		}
	}
	var next *quivrplugin.FetchRequest
	for _, source := range replicas {
		page := fetch(t, source, req, offset, "63")
		next = fetchRequest(t, server.URL, page.Checkpoint, `,"batch_size":1,"member_pattern":"*.xml"`)
	}
	// No complete item is available on the wire for this call. Canceling
	// while waiting for it must leave the decoder usable by the next fetch.
	call, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	page, err := replicas[0].Fetch(call, next)
	cancel()
	var transient *quivrplugin.Error
	if page != nil || !errors.As(err, &transient) || transient.Code != "archive_warming" || transient.Class != quivrplugin.ClassTransient || transient.RetryAfter != time.Second {
		t.Fatalf("interrupted warm page returned %+v, %v, want archive_warming with a one-second retry", page, err)
	}
	close(tail)
	fetch(t, replicas[0], next, offset+1, "64")
	if got := gets.Load(); got != int64(len(replicas)) {
		t.Fatalf("got %d downloads, want one stream per replica through resume and cancellation", got)
	}
}
