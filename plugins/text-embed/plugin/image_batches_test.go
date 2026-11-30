package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// imageRig records every image request on synctest's virtual clock. refuse
// answers 413 to any request whose body contains it.
type imageRig struct {
	ing    *ingester
	refuse string

	mu       sync.Mutex
	sizes    []int
	priority []string
	mixed    bool // a request carried both pure and joint image items
}

func newImageRig(t *testing.T, waitMS int) *imageRig {
	t.Helper()
	rig := &imageRig{}
	c, err := parseConfiguration([]byte(fmt.Sprintf(`{"format":"openai","base_url":"http://embeddings.invalid","auth":"bearer","model":"m","dimensions":8,"enable_images":true,"emit_joint_image_vector":true,"batch_wait_ms":%d}`, waitMS)))
	if err != nil {
		t.Fatal(err)
	}
	rig.ing = newIngester(c, "key", slog.New(slog.DiscardHandler))
	rig.ing.provider.client = &http.Client{Transport: roundTripFunc(rig.roundTrip)}
	rig.ing.documents.provider.client = rig.ing.provider.client // the text batcher keeps its own copy
	return rig
}

func (r *imageRig) roundTrip(req *http.Request) (*http.Response, error) {
	var body struct {
		Input []json.RawMessage `json:"input"`
	}
	raw, _ := io.ReadAll(req.Body)
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	images, joint := 0, 0
	for _, item := range body.Input {
		if item[0] == '{' {
			images++
			if bytes.Contains(item, []byte(`"text"`)) {
				joint++
			}
		}
	}
	r.mu.Lock()
	if images > 0 {
		r.sizes = append(r.sizes, images)
	}
	r.mixed = r.mixed || joint > 0 && joint < images
	r.priority = append(r.priority, req.Header.Get("X-Quivr-Priority"))
	r.mu.Unlock()
	if r.refuse != "" && bytes.Contains(raw, []byte(r.refuse)) {
		return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: req}, nil
	}
	data := make([]map[string]any, len(body.Input))
	for n := range body.Input {
		vector := make([]float32, 8)
		vector[n%8] = 1
		data[n] = map[string]any{"index": n, "embedding": vector}
	}
	encoded, _ := json.Marshal(map[string]any{"data": data})
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(encoded)), Request: req}, nil
}

func (r *imageRig) callSizes() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sizes)
}

// version is a Version of org with the given number of distinct photos; with
// a caption it also asks for one joint image+text vector per photo.
func (r *imageRig) version(t *testing.T, org, name string, photos int, caption bool) *quivrplugin.IngestRequest {
	t.Helper()
	c := r.ing.config
	req := ingestRequest(c, "", true)
	req.OrganizationID, req.InvocationID = org, name
	if caption {
		req.Parts = []quivrplugin.IngestPart{{Key: "caption", Role: "caption", Text: "Boats in the harbour " + name}}
	} else {
		req.Parts = nil
	}
	for n := range photos {
		req.BlobParts = append(req.BlobParts, fileBlob(t, fmt.Sprintf("%s-%d", name, n), "image/jpeg", []byte(fmt.Sprintf("jpeg %s %s %d", org, name, n))))
	}
	return req
}

func (r *imageRig) embed(reqs ...*quivrplugin.IngestRequest) []error {
	errs := make([]error, len(reqs))
	var wg sync.WaitGroup
	for n, req := range reqs {
		wg.Go(func() { _, errs[n] = r.ing.SegmentAndEmbed(context.Background(), req) })
	}
	wg.Wait()
	return errs
}

// Protects cross-Version image batching: concurrent Versions of one
// Organization share requests up to maxImagesPerRequest images, Organizations
// and pure/joint kinds never share one, and BatchWaitMS == 0 sends each
// Version's images on its own.
func TestImageBatcherCoalescesAcrossVersions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		waitMS int
		build  func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest
		want   []int
	}{
		{"single photos share one request", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "org", "b", 1, false), r.version(t, "org", "c", 1, false)}
		}, []int{3}},
		{"at most eight images per request", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			var reqs []*quivrplugin.IngestRequest
			for n := range 5 {
				reqs = append(reqs, r.version(t, "org", fmt.Sprint(n), 2, false))
			}
			return reqs
		}, []int{2, 8}},
		{"organizations are isolated", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "other", "b", 1, false)}
		}, []int{1, 1}},
		{"pure and joint inputs are separate requests", 25, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, true), r.version(t, "org", "b", 1, true), r.version(t, "org", "c", 1, true)}
		}, []int{3, 3}},
		{"batching disabled", 0, func(t *testing.T, r *imageRig) []*quivrplugin.IngestRequest {
			return []*quivrplugin.IngestRequest{r.version(t, "org", "a", 1, false), r.version(t, "org", "b", 1, false)}
		}, []int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rig := newImageRig(t, tc.waitMS)
				for _, err := range rig.embed(tc.build(t, rig)...) {
					if err != nil {
						t.Fatal(err)
					}
				}
				got := rig.callSizes()
				slices.Sort(got)
				if !slices.Equal(got, tc.want) || rig.mixed {
					t.Fatalf("image requests of %v images (mixed kinds: %t), want %v", got, rig.mixed, tc.want)
				}
				for _, p := range rig.priority {
					if p != "bulk" {
						t.Fatalf("document image request sent priority %q, want bulk", p)
					}
				}
			})
		})
	}
}

// Protects refusal isolation: a Version whose image the service refuses does
// not fail the other Versions that shared its request.
func TestImageBatcherIsolatesARefusedVersion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rig := newImageRig(t, 25)
		reqs := []*quivrplugin.IngestRequest{rig.version(t, "org", "a", 1, false), rig.version(t, "org", "deny", 1, false), rig.version(t, "org", "c", 1, false)}
		rig.refuse = base64.StdEncoding.EncodeToString([]byte("jpeg org deny 0"))
		errs := rig.embed(reqs...)
		var refusal *quivrplugin.IngestError
		if errs[0] != nil || errs[2] != nil || !errors.As(errs[1], &refusal) || refusal.Retryable {
			t.Fatalf("errors %v, want only the refused Version to fail terminally", errs)
		}
		if got := rig.callSizes(); got[0] != 3 {
			t.Fatalf("image requests %v, want the shared request of 3 first", got)
		}
	})
}
