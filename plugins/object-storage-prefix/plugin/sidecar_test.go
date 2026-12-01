package plugin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// A document names its media file among other renditions; only the one in
// the configured bucket can be attached.
func sidecarDocument(refs ...string) []byte {
	var b strings.Builder
	b.WriteString(`<newsItem><contentMeta><description role="drol:caption">Boats at dawn</description></contentMeta><contentSet>`)
	for _, r := range refs {
		b.WriteString(`<remoteContent rendition="rnd:highRes" href="` + r + `"/>`)
	}
	b.WriteString(`</contentSet></newsItem>`)
	return []byte(b.String())
}

func sidecarConfigFor(endpoint string, extra map[string]any) map[string]any {
	sidecars := map[string]any{
		"patterns":          []string{"feed/20*/**/*.xml"},
		"reference_pattern": `<remoteContent[^>]*\shref="([^"]+)"`,
		"media_patterns":    []string{"feed/binary/**"},
	}
	for k, v := range extra {
		sidecars[k] = v
	}
	return map[string]any{
		"bucket": "photos", "prefix": "feed/", "region": "eu-west-3", "endpoint": endpoint,
		"checkpoint_mode":         "timestamp",
		"media_type_by_extension": map[string]string{".xml": "application/vnd.iptc.g2.newsitem+xml"},
		// One Record per photo: the media file's encoded id names it.
		"record_key_pattern": `/([^/]+?)(?:_[a-z]+\.jpg|-[0-9]+\.xml)$`,
		"sidecars":           sidecars,
	}
}

type sidecarRun struct {
	t    *testing.T
	conn *PrefixConnector
	req  *quivrplugin.FetchRequest
}

func newSidecarRun(t *testing.T, cfg map[string]any, now time.Time) *sidecarRun {
	t.Helper()
	conn := NewPrefixConnector()
	t.Cleanup(conn.Close)
	req := &quivrplugin.FetchRequest{OrganizationID: "org-1", Credential: makeCred(t), Checkpoint: json.RawMessage("null"), Now: now}
	req.Connector.ID, req.Connector.Kind, req.Connector.Config = "inst-1", Kind, makeConfig(t, cfg)
	return &sidecarRun{t: t, conn: conn, req: req}
}

// fetch runs one page and carries its checkpoint to the next.
func (r *sidecarRun) fetch(now time.Time) *quivrplugin.Page {
	r.t.Helper()
	r.req.Now = now
	page, err := r.conn.Fetch(context.Background(), r.req)
	if err != nil {
		r.t.Fatalf("fetch: %v", err)
	}
	r.req.Checkpoint, _ = json.Marshal(page.Checkpoint)
	return page
}

func (r *sidecarRun) open(at quivrplugin.Attachment) string {
	r.t.Helper()
	q := &quivrplugin.AttachmentRequest{OrganizationID: "org-1", Credential: r.req.Credential, Attachment: at}
	q.Connector.ID, q.Connector.Config = r.req.Connector.ID, r.req.Connector.Config
	rc, err := r.conn.OpenAttachment(context.Background(), q)
	if err != nil {
		r.t.Fatalf("open %s: %v", at.Ref, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return string(b)
}

func position(t *testing.T, item quivrplugin.Item) *big.Int {
	t.Helper()
	n, ok := new(big.Int).SetString(item.SourcePosition, 10)
	if !ok {
		t.Fatalf("item %s has no decimal position: %q", item.RecordKey, item.SourcePosition)
	}
	return n
}

// shape describes an item as record key and attachment roles and objects.
func shape(item quivrplugin.Item) string {
	parts := []string{item.RecordKey}
	for _, at := range item.Attachments {
		var ref objectRef
		_ = json.Unmarshal([]byte(at.Ref), &ref)
		parts = append(parts, at.Key+"/"+at.Role+"="+ref.Key)
	}
	return strings.Join(parts, " ")
}

func shapes(page *quivrplugin.Page) []string {
	out := []string{}
	for _, item := range page.Items {
		out = append(out, shape(item))
	}
	return out
}

// The media file key is percent-encoded once more in the document's URL.
const (
	mediaKey    = "feed/binary/abc%2Fdef_hr.jpg"
	documentKey = "feed/2026/01/02/03/abc%2Fdef-1.xml"
	pairShape   = "abc%2Fdef source/source=" + documentKey + " media/companion=" + mediaKey
	aloneShape  = "abc%2Fdef source/source=" + mediaKey
)

func mediaURL(endpoint string) string { return endpoint + "/photos/feed/binary/abc%252Fdef_hr.jpg" }

// Both arrival orders converge on one Record whose paired item outranks the
// lone media file, and a media file without a document ingests as before.
func TestSidecarPairsADocumentWithItsMediaInEitherArrivalOrder(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	pixels := []byte("\xff\xd8\xff jpeg pixels")
	media := fakeObj{Key: mediaKey, ETag: `"m1"`, ContentType: "image/jpeg", Body: pixels}
	lone := fakeObj{Key: "feed/binary/zzz_hr.jpg", ETag: `"z1"`, ContentType: "image/jpeg", Body: []byte("other pixels"), LastModified: t0}
	document := func(endpoint string, at time.Time) fakeObj {
		return fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: at, ContentType: "application/xml",
			Body: sidecarDocument("https://cdn.example.org/abc_hr.jpg", mediaURL(endpoint))}
	}

	t.Run("media file first", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[lone.Key] = media, lone
		run := newSidecarRun(t, sidecarConfigFor(srv.URL, nil), t0)
		first := run.fetch(t0)
		if got := shapes(first); strings.Join(got, "|") != aloneShape+"|zzz source/source=feed/binary/zzz_hr.jpg" {
			t.Fatalf("before the document: %v", got)
		}
		s3.objects[documentKey] = document(srv.URL, t0.Add(time.Minute))
		second := run.fetch(t0.Add(time.Minute))
		if got := shapes(second); len(got) != 1 || got[0] != pairShape {
			t.Fatalf("after the document: %v, want %s", got, pairShape)
		}
		if position(t, second.Items[0]).Cmp(position(t, first.Items[0])) <= 0 {
			t.Fatalf("paired position %s does not outrank the lone media file's %s", second.Items[0].SourcePosition, first.Items[0].SourcePosition)
		}
		if got := run.open(second.Items[0].Attachments[1]); got != string(pixels) {
			t.Fatalf("companion bytes %q", got)
		}
		if at := second.Items[0].Attachments; at[0].MediaType != "application/vnd.iptc.g2.newsitem+xml" || at[1].MediaType != "image/jpeg" || at[1].SHA256 == "" || *at[1].SizeBytes != int64(len(pixels)) {
			t.Fatalf("attachments %+v", at)
		}
	})

	t.Run("document first", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		s3.objects[documentKey] = document(srv.URL, t0)
		run := newSidecarRun(t, sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600}), t0)
		if waiting := run.fetch(t0); len(waiting.Items) != 0 || waiting.Diagnostics["documents_waiting"] != 1 {
			t.Fatalf("a document without its media file was not kept waiting: %v %v", shapes(waiting), waiting.Diagnostics)
		}
		media.LastModified = t0.Add(time.Minute)
		s3.objects[media.Key] = media
		paired := run.fetch(t0.Add(time.Minute))
		if got := shapes(paired); len(got) != 1 || got[0] != pairShape || paired.Diagnostics["documents_waiting"] != 0 {
			t.Fatalf("when the media file arrives: %v %v, want only %s", got, paired.Diagnostics, pairShape)
		}
	})

	t.Run("media file listed after its pair", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[documentKey] = media, document(srv.URL, t0)
		cfg := sidecarConfigFor(srv.URL, nil)
		cfg["checkpoint_mode"], cfg["batch_size"] = "key", 1
		run := newSidecarRun(t, cfg, t0)
		paired := run.fetch(t0)
		resume := run.req.Checkpoint
		// The checkpoint remembers the attached media file: it is not
		// ingested again on its own.
		if skipped := run.fetch(t0); shapes(paired)[0] != pairShape || len(skipped.Items) != 0 {
			t.Fatalf("pages %v then %v", shapes(paired), shapes(skipped))
		}
		// Once forgotten (at most 64 are kept), the lone item still ranks below.
		var cp map[string]any
		_ = json.Unmarshal(resume, &cp)
		delete(cp, "attached")
		run.req.Checkpoint, _ = json.Marshal(cp)
		later := run.fetch(t0)
		if len(later.Items) != 1 || shapes(later)[0] != aloneShape {
			t.Fatalf("after the pair: %v", shapes(later))
		}
		if position(t, later.Items[0]).Cmp(position(t, paired.Items[0])) >= 0 {
			t.Fatalf("the lone media file read after its pair (position %s) would replace it (position %s)", later.Items[0].SourcePosition, paired.Items[0].SourcePosition)
		}
	})

	t.Run("media file overwritten after its pair", func(t *testing.T) {
		s3 := newFakeS3()
		srv := httptest.NewServer(s3)
		defer srv.Close()
		media.LastModified = t0
		s3.objects[media.Key], s3.objects[documentKey] = media, document(srv.URL, t0)
		cfg := sidecarConfigFor(srv.URL, nil)
		cfg["checkpoint_mode"], cfg["batch_size"] = "key", 1
		run := newSidecarRun(t, cfg, t0)
		first := run.fetch(t0)
		s3.objects[media.Key] = fakeObj{Key: media.Key, ETag: `"m2"`, LastModified: t0, ContentType: "image/jpeg", Body: []byte("retouched pixels")}
		again := run.fetch(t0)
		if shapes(first)[0] != pairShape || len(again.Items) != 1 || shapes(again)[0] != pairShape || run.open(again.Items[0].Attachments[1]) != "retouched pixels" {
			t.Fatalf("an overwritten media file was not paired again: %v then %v", shapes(first), shapes(again))
		}
		if position(t, again.Items[0]).Cmp(position(t, first.Items[0])) <= 0 || again.Items[0].Revision == first.Items[0].Revision {
			t.Fatalf("the new pair does not replace the first: positions %s then %s", first.Items[0].SourcePosition, again.Items[0].SourcePosition)
		}
	})
}

// A document whose media file never arrives is ingested alone, under the
// media file's Record, once its wait is over.
func TestSidecarWaitEndsWithTheDocumentAlone(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s3 := newFakeS3()
	srv := httptest.NewServer(s3)
	defer srv.Close()
	s3.objects[documentKey] = fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: t0, Body: sidecarDocument(mediaURL(srv.URL))}
	run := newSidecarRun(t, sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600}), t0)
	for _, at := range []time.Time{t0, t0.Add(599 * time.Second)} {
		if page := run.fetch(at); len(page.Items) != 0 {
			t.Fatalf("emitted before the wait is over: %v", shapes(page))
		}
	}
	page := run.fetch(t0.Add(600 * time.Second))
	want := "abc%2Fdef source/source=" + documentKey
	if got := shapes(page); len(got) != 1 || got[0] != want || position(t, page.Items[0]).Cmp(pairBand) <= 0 || page.Diagnostics["documents_alone"] != int64(1) {
		t.Fatalf("after the wait: %v %v, want %s in the paired band", got, page.Diagnostics, want)
	}
}

// Without a reference to its own bucket, a document is an ordinary object,
// and re-reading the same objects gives the same revisions.
func TestSidecarWithoutABucketReferenceAndRedelivery(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	s3 := newFakeS3(
		fakeObj{Key: "feed/2026/01/02/03/ext-1.xml", ETag: `"e1"`, LastModified: t0, Body: sidecarDocument("https://cdn.example.org/ext_hr.jpg", "s3://other-bucket/feed/binary/ext_hr.jpg")},
		fakeObj{Key: "feed/binary/ext_hr.jpg", ETag: `"e2"`, LastModified: t0, Body: []byte("pixels")},
		fakeObj{Key: documentKey, ETag: `"d1"`, LastModified: t0, Body: sidecarDocument("../../../../binary/abc%252Fdef_hr.jpg")},
		fakeObj{Key: mediaKey, ETag: `"m1"`, LastModified: t0, Body: []byte("pixels")},
	)
	srv := httptest.NewServer(s3)
	defer srv.Close()
	cfg := sidecarConfigFor(srv.URL, nil)
	cfg["checkpoint_mode"] = "key"
	var revisions []string
	for range 2 {
		run := newSidecarRun(t, cfg, t0)
		page := run.fetch(t0)
		want := []string{pairShape, "ext source/source=feed/2026/01/02/03/ext-1.xml", "ext source/source=feed/binary/ext_hr.jpg"}
		if got := shapes(page); strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("items %v, want %v", got, want)
		}
		if page.Items[1].SourcePosition != "2" {
			t.Fatalf("an unpaired document left the ordinary positions: %q", page.Items[1].SourcePosition)
		}
		var run1 []string
		for _, item := range page.Items {
			run1 = append(run1, item.Revision)
		}
		if revisions != nil && strings.Join(run1, ",") != strings.Join(revisions, ",") {
			t.Fatalf("re-delivery changed revisions: %v then %v", revisions, run1)
		}
		revisions = run1
	}
	// Media files ingested only through a document leave the lone one out.
	cfg["sidecars"].(map[string]any)["ingest_lone_media"] = false
	page := newSidecarRun(t, cfg, t0).fetch(t0)
	if got := shapes(page); strings.Join(got, "|") != pairShape+"|ext source/source=feed/2026/01/02/03/ext-1.xml" {
		t.Fatalf("without lone media files: %v", got)
	}
}

// Only references that address the configured bucket, inside the prefix and
// the media patterns, resolve; nothing else is ever read.
func TestSidecarReferencesResolveOnlyToTheConfiguredBucket(t *testing.T) {
	base := func(endpoint string, hosts ...string) prefixConfig {
		cfg := sidecarConfigFor(endpoint, map[string]any{"reference_hosts": hosts})
		if endpoint == "" {
			delete(cfg, "endpoint")
		}
		c, err := decodeConfig(makeConfig(t, cfg))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	aws := base("", "media.example.org")
	minio := base("http://127.0.0.1:9000")
	for _, tc := range []struct {
		name string
		c    prefixConfig
		ref  string
		want string
	}{
		{"virtual-hosted regional", aws, "https://photos.s3.eu-west-3.amazonaws.com/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"virtual-hosted global", aws, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg?versionId=1", "feed/binary/a_hr.jpg"},
		{"path style", aws, "https://s3.eu-west-3.amazonaws.com/photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"key encoded twice", aws, "https://photos.s3.amazonaws.com/feed/binary/a%252Fb_hr.jpg", "feed/binary/a%2Fb_hr.jpg"},
		{"XML entity", aws, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg?x=1&amp;y=2", "feed/binary/a_hr.jpg"},
		{"reference host", aws, "https://media.example.org/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"s3 URL", aws, "s3://photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"relative", aws, "../../../../binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"endpoint path style", minio, "http://127.0.0.1:9000/photos/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"endpoint virtual-hosted", minio, "http://photos.127.0.0.1:9000/feed/binary/a_hr.jpg", "feed/binary/a_hr.jpg"},
		{"another bucket", aws, "https://other.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"another bucket by path", aws, "https://s3.amazonaws.com/other/feed/binary/a_hr.jpg", ""},
		{"another s3 bucket", aws, "s3://other/feed/binary/a_hr.jpg", ""},
		{"another region", aws, "https://photos.s3.us-east-1.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"external host", aws, "https://cdn.example.org/feed/binary/a_hr.jpg", ""},
		{"lookalike host", aws, "https://photos.s3.amazonaws.com.example.org/feed/binary/a_hr.jpg", ""},
		{"credentials in the URL", aws, "https://user:pass@photos.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
		{"other port", aws, "https://photos.s3.amazonaws.com:8443/feed/binary/a_hr.jpg", ""},
		{"other scheme", aws, "file:///feed/binary/a_hr.jpg", ""},
		{"escapes the bucket", aws, "../../../../../../etc/passwd", ""},
		{"outside the media patterns", aws, "s3://photos/feed/other/a_hr.jpg", ""},
		{"outside the prefix", aws, "s3://photos/elsewhere/binary/a_hr.jpg", ""},
		{"a document", aws, "s3://photos/feed/2026/01/02/03/b-1.xml", ""},
		{"endpoint ignores Amazon hosts", minio, "https://photos.s3.amazonaws.com/feed/binary/a_hr.jpg", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.c.resolveReference(documentKey, tc.ref)
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("%s resolved to %q %v, want %q", tc.ref, got, ok, tc.want)
			}
		})
	}
	if refs := aws.mediaReferences(documentKey, sidecarDocument("https://cdn.example.org/x.jpg", "s3://photos/feed/binary/a_hr.jpg", "s3://photos/feed/binary/a_hr.jpg")); len(refs) != 1 || refs[0] != "feed/binary/a_hr.jpg" {
		t.Fatalf("references %v", refs)
	}
	for _, sidecars := range []map[string]any{
		{"patterns": []string{"**/*.xml"}, "media_patterns": []string{"**"}, "reference_pattern": "href"},
		{"patterns": []string{"**/*.xml"}, "reference_pattern": `href="([^"]+)"`},
		{"patterns": []string{"**/*.xml"}, "media_patterns": []string{"**"}, "reference_pattern": `href="([^"]+)"`, "reference_hosts": []string{"https://x"}},
	} {
		if _, err := decodeConfig(makeConfig(t, map[string]any{"bucket": "b", "prefix": "", "region": "r", "sidecars": sidecars})); err == nil {
			t.Fatalf("invalid sidecars %v were accepted", sidecars)
		}
	}
}

// Waiting documents become ready together: the page keeps its item and byte
// bounds and asks for the next page instead of a later poll, a media file a
// waiting document names is left for it, and a document pairs with any
// media file it names, not only the first.
func TestSidecarPendingDocumentsRespectPageBounds(t *testing.T) {
	t0 := time.Date(2026, 1, 2, 3, 0, 0, 0, time.UTC)
	big := strings.Repeat("x", 21<<20)
	for _, tc := range []struct {
		name  string
		extra map[string]any
		body  string
		want  []int
	}{
		{"batch size", map[string]any{"batch_size": 2}, "pixels", []int{2, 1}},
		{"page bytes", map[string]any{"max_object_bytes": 22 << 20}, big, []int{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s3 := newFakeS3()
			srv := httptest.NewServer(s3)
			defer srv.Close()
			cfg := sidecarConfigFor(srv.URL, map[string]any{"wait_seconds": 600})
			for k, v := range tc.extra {
				cfg[k] = v
			}
			for _, id := range []string{"a", "b", "c"} {
				key := "feed/2026/01/02/03/" + id + "-1.xml"
				// The second reference is the one that arrives.
				s3.objects[key] = fakeObj{Key: key, ETag: `"d-` + id + `"`, LastModified: t0, Body: sidecarDocument(srv.URL+"/photos/feed/binary/"+id+"_lr.jpg", srv.URL+"/photos/feed/binary/"+id+"_hr.jpg")}
			}
			run := newSidecarRun(t, cfg, t0)
			if page := run.fetch(t0); len(page.Items) != 0 || page.Diagnostics["documents_waiting"] != 3 {
				t.Fatalf("waiting: %v %v", shapes(page), page.Diagnostics)
			}
			for _, id := range []string{"a", "b", "c"} {
				key := "feed/binary/" + id + "_hr.jpg"
				s3.objects[key] = fakeObj{Key: key, ETag: `"m-` + id + `"`, LastModified: t0.Add(time.Minute), Body: []byte(tc.body)}
			}
			var got []int
			paired := 0
			for page := run.fetch(t0.Add(time.Minute)); ; page = run.fetch(t0.Add(time.Minute)) {
				got = append(got, len(page.Items))
				for _, item := range page.Items {
					if len(item.Attachments) == 2 && strings.HasSuffix(shape(item), "_hr.jpg") {
						paired++
					}
				}
				if !page.More || len(got) > 5 {
					break
				}
			}
			if strings.Trim(strings.Join(strings.Fields(fmt.Sprint(got)), ","), "[]") != strings.Trim(strings.Join(strings.Fields(fmt.Sprint(tc.want)), ","), "[]") || paired != 3 {
				t.Fatalf("pages of %v items with %d pairs, want %v and 3", got, paired, tc.want)
			}
		})
	}
}

// The paired band starts above every position the connector gives a lone
// object once sidecars are configured, within the protocol's 256 characters.
func TestSidecarBandOutranksEveryLonePosition(t *testing.T) {
	cfg := sidecarConfigFor("", map[string]any{})
	delete(cfg, "endpoint")
	delete(cfg, "record_key_pattern")
	cfg["source_position_pattern"] = `-([0-9]+)\.`
	c, err := decodeConfig(makeConfig(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	highest := strings.Repeat("9", maxLonePositionDigits)
	if _, pos, err := c.identity("feed/binary/a-"+highest+".jpg", 1); err != nil || pos != highest {
		t.Fatalf("the highest lone position was refused: %q %v", pos, err)
	}
	if _, _, err := c.identity("feed/binary/a-1"+highest+".jpg", 1); err == nil {
		t.Fatal("a lone position above the band was accepted")
	}
	lowest, top := new(big.Int), new(big.Int)
	lowest.SetString(pairedPosition("0"), 10)
	top.SetString(highest, 10)
	if lowest.Cmp(top) <= 0 || len(pairedPosition(highest)) > 256 {
		t.Fatalf("band %s does not start above %d-digit lone positions within 256 characters", pairedPosition("0")[:8], maxLonePositionDigits)
	}
}
