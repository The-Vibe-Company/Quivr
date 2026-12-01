package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/The-Vibe-Company/quivr/sdks/go/quivrplugin"
)

// Observe the admission select after preflight validation, before canceling a
// queued caller. No production hook or scheduler delay is needed.
type tokenizerWaitContext struct {
	context.Context
	started chan struct{}
	once    sync.Once
}

func (c *tokenizerWaitContext) Done() <-chan struct{} {
	done := c.Context.Done()
	c.once.Do(func() { close(c.started) })
	return done
}

// Owns local helper concurrency and recovery. Existing packing tests own cuts;
// this fake replaces only the external executable, using request barriers.
func TestLocalTokenizerOverlapsAndRecovers(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	socket := filepath.Join(dir, "control.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	script := filepath.Join(dir, "python")
	source := fmt.Sprintf(`#!%s
import json,os,socket,sys
s=socket.socket(socket.AF_UNIX)
s.connect(sys.argv[4])
s.sendall((json.dumps({'pid':os.getpid(),'text':'startup'})+'\n').encode())
s.recv(1)
s.close()
print('ready',flush=True)
for line in sys.stdin:
    rows=json.loads(line)
    s=socket.socket(socket.AF_UNIX)
    s.connect(sys.argv[4])
    s.sendall((json.dumps({'pid':os.getpid(),'text':rows[0]['text']})+'\n').encode())
    action=s.recv(1)
    s.close()
    if action==b'x': sys.exit(1)
    print(json.dumps([{'tokens':3,'offsets':[[0,1],[1,2],[2,3]]} for row in rows]),flush=True)
`, python)
	if err := os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	c := testConfig("openai", "http://127.0.0.1:9")
	c.Tokenizer = &tokenizerConfiguration{Python: script, Model: socket, SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	c.TokenizerProcesses = 2
	i := newIngester(c, "", slog.New(slog.DiscardHandler))
	if closer, ok := i.tokenizer.(interface{ Close() }); ok {
		t.Cleanup(closer.Close)
	}
	type request struct {
		net.Conn
		Text string
		PID  int
	}
	entered := make(chan request, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var payload struct {
				Text string `json:"text"`
				PID  int    `json:"pid"`
			}
			if json.NewDecoder(conn).Decode(&payload) != nil {
				_ = conn.Close()
				continue
			}
			entered <- request{conn, payload.Text, payload.PID}
		}
	}()
	event := func() request {
		t.Helper()
		select {
		case r := <-entered:
			t.Cleanup(func() { _ = r.Close() })
			return r
		case <-time.After(3 * time.Second):
			t.Fatal("concurrent tokenizer request did not enter before held exchanges completed")
			return request{}
		}
	}
	next := func() request {
		t.Helper()
		for {
			r := event()
			if r.Text != "startup" {
				return r
			}
			if _, err := r.Write([]byte("r")); err != nil {
				t.Fatal(err)
			}
		}
	}
	type result struct {
		out []tokenEncoding
		err error
	}
	start := func(ctx context.Context, text string) <-chan result {
		done := make(chan result, 1)
		go func() { out, err := i.tokenizer.Encode(ctx, []tokenInput{{Text: text}}); done <- result{out, err} }()
		return done
	}
	finish := func(done <-chan result, success bool) {
		t.Helper()
		select {
		case r := <-done:
			if success {
				if r.err != nil || len(r.out) != 1 || r.out[0].Tokens != 3 || len(r.out[0].Offsets) != 3 {
					t.Fatalf("encoding = %+v, error %v", r.out, r.err)
				}
			} else if r.err == nil {
				t.Fatal("failed helper unexpectedly succeeded")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("tokenizer call failed to complete")
		}
	}
	release := func(r request, action string) {
		t.Helper()
		if _, err := r.Write([]byte(action)); err != nil {
			t.Fatal(err)
		}
	}
	// Startup is held beyond a caller's deadline. Cancellation must leave
	// both helpers alive so subsequent calls use those exact processes.
	startupA, startupB := event(), event()
	coldCtx, cancelCold := context.WithCancel(t.Context())
	defer cancelCold()
	waitingCold := &tokenizerWaitContext{Context: coldCtx, started: make(chan struct{})}
	cold := start(waitingCold, "cold")
	select {
	case <-waitingCold.started:
	case <-time.After(3 * time.Second):
		t.Fatal("cold caller did not reach admission")
	}
	cancelCold()
	finish(cold, false)
	release(startupA, "r")
	release(startupB, "r")
	first := start(t.Context(), "one")
	a := next()
	second := start(t.Context(), "two")
	b := next()
	if (a.PID != startupA.PID && a.PID != startupB.PID) || (b.PID != startupA.PID && b.PID != startupB.PID) {
		t.Fatal("startup cancellation replaced a healthy helper")
	}
	if a.PID == b.PID {
		t.Fatal("concurrent exchanges shared a process")
	}
	// Fill both slots and cancel a caller at the admission select.
	canceled, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := &tokenizerWaitContext{Context: canceled, started: make(chan struct{})}
	queued := start(waiting, "queued")
	select {
	case <-waiting.started:
	case <-time.After(3 * time.Second):
		t.Fatal("queued caller did not reach admission")
	}
	cancel()
	finish(queued, false)
	select {
	case r := <-entered:
		t.Fatalf("canceled queued request entered: %s", r.Text)
	default:
	}
	third := start(t.Context(), "three")
	release(a, "r")
	finish(first, true)
	d := next()
	if d.Text != "three" || d.PID != a.PID {
		t.Fatalf("next request did not reuse the available helper: %+v", d)
	}
	// Crash one helper while the other still has a request in progress.
	release(b, "x")
	finish(second, false)
	replacement := start(t.Context(), "replacement")
	e := next()
	if e.PID == b.PID || e.PID == a.PID {
		t.Fatal("crashed helper was not replaced independently")
	}
	release(e, "r")
	finish(replacement, true)
	release(d, "r")
	finish(third, true)
	// A cancelled exchange returns promptly while its helper drains the answer.
	heldCtx, cancelHeld := context.WithCancel(t.Context())
	defer cancelHeld()
	held := start(heldCtx, "held")
	h := next()
	healthy := start(t.Context(), "healthy")
	f := next()
	release(f, "r")
	finish(healthy, true)
	cancelHeld()
	finish(held, false)
	release(h, "r")
	// Hold the healthy process so the next call must use the recovered slot.
	occupy := start(t.Context(), "occupy")
	g := next()
	recovered := start(t.Context(), "recovered")
	j := next()
	if j.PID != h.PID && g.PID != h.PID {
		t.Fatal("caller cancellation replaced the healthy helper")
	}
	if j.PID == g.PID {
		t.Fatal("recovered request shared an occupied helper")
	}
	release(j, "r")
	finish(recovered, true)
	release(g, "r")
	finish(occupy, true)
}

// Owns omitting offsets for Special=true rows in the real Python tokenizer
// helper and exact zero-alloc JSON sizing in encodeBatch.
func TestTokenizerSpecialOmitsOffsetsAndJSONSizeExact(t *testing.T) {
	tok := newFakeLocalTokenizer(t)
	inputs := []tokenInput{
		{Text: "hello world body passage", Special: false},
		{Text: "title: Doc | text: hello world body passage", Special: true},
		{Text: "hello world body passage", NoOffsets: true},
	}
	out, err := encodeBatch(t.Context(), tok, inputs)
	if err != nil {
		t.Fatalf("encodeBatch: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("len(out) = %d, want 3", len(out))
	}
	if out[0].Tokens <= 0 || len(out[0].Offsets) != out[0].Tokens {
		t.Fatalf("non-special row must return full offsets: %+v", out[0])
	}
	if out[1].Tokens <= 0 || len(out[1].Offsets) != 0 {
		t.Fatalf("special row must omit offsets: %+v", out[1])
	}
	if out[2].Tokens != out[0].Tokens || len(out[2].Offsets) != 0 {
		t.Fatalf("count-only row must keep the count and omit offsets: %+v", out[2])
	}

	// Verify byteCounter also omits offsets on Special=true and count-only rows,
	// counting the same as with offsets, invalid UTF-8 included.
	inputs = append(inputs, tokenInput{Text: "caf\xc3\xa9 \xff"}, tokenInput{Text: "caf\xc3\xa9 \xff", NoOffsets: true})
	bcOut, err := (byteCounter{}).Encode(t.Context(), inputs)
	if err != nil {
		t.Fatalf("byteCounter.Encode: %v", err)
	}
	if bcOut[1].Tokens != len(inputs[1].Text)+specialTokens || len(bcOut[1].Offsets) != 0 {
		t.Fatalf("byteCounter special row: %+v", bcOut[1])
	}
	for _, pair := range [][2]int{{0, 2}, {3, 4}} {
		if full, count := bcOut[pair[0]], bcOut[pair[1]]; count.Tokens != full.Tokens || len(count.Offsets) != 0 {
			t.Fatalf("byteCounter count-only row %+v, offsets row %d tokens", count, full.Tokens)
		}
	}

	// Verify tokenInputJSONSize matches json.Marshal across every ASCII byte,
	// HTML-escaped characters, Unicode line/paragraph separators, multi-byte
	// UTF-8, and invalid UTF-8 bytes.
	samples := []string{
		"",
		"plain ascii 12345",
		`quotes " and \ backslashes`,
		"html <tag> & > <",
		"lines\n\r\t\b\f\x00\x1f",
		"unicode café 日本語 🚀 \u2028 \u2029",
		string([]byte{0xff, 0xfe, 'a', 0x80}),
	}
	var allASCII []byte
	for b := 0; b < 128; b++ {
		allASCII = append(allASCII, byte(b))
	}
	samples = append(samples, string(allASCII))
	for _, s := range samples {
		for _, in := range []tokenInput{{Text: s}, {Text: s, Special: true}, {Text: s, NoOffsets: true}, {Text: s, Special: true, NoOffsets: true}} {
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if got := tokenInputJSONSize(in); got != len(raw) {
				t.Fatalf("tokenInputJSONSize(%+v) = %d, want %d (raw=%q)", in, got, len(raw), raw)
			}
		}
	}

	// Oversized first row (> 4 MiB JSON line cap) is rejected before Encode is called.
	counter := &countingWordCounter{}
	oversized := []tokenInput{{Text: strings.Repeat("a", maxTokenizerLineBytes), Special: true}}
	_, err = encodeBatch(t.Context(), counter, oversized)
	var ingestErr *quivrplugin.IngestError
	if !errors.As(err, &ingestErr) || ingestErr.Code != "tokenizer_unavailable" || !ingestErr.Retryable {
		t.Fatalf("oversized first row err = %v, want retryable tokenizer_unavailable IngestError", err)
	}
	if got := counter.calls.Load(); got != 0 {
		t.Fatalf("Encode called %d times for oversized first row, want 0", got)
	}
}

// Owns query-vs-ingestion tokenizer isolation: saturating every ingestion
// tokenizer slot with blocked exchanges must never block live EmbedQuery calls
// (on either the local CPU query encoder or the remote provider path), while
// preserving the EmbeddingGemma 2 query prefix and max-token validation.
func TestEmbedQueryNotBlockedBySaturatedIngestionTokenizer(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	controlAddr := listener.Addr().String()
	script := filepath.Join(dir, "python")
	// Fake helper distinguishes document batches (Special=false) from query
	// counting (Special=true) via a loopback control socket so the test can
	// hold every ingestion slot open deterministically without sleeps.
	source := fmt.Sprintf(`#!%s
import json,os,socket,sys
print('ready',flush=True)
host,port=sys.argv[4].rsplit(':',1)
for line in sys.stdin:
    rows=json.loads(line)
    if not rows[0].get('special', False):
        s=socket.create_connection((host,int(port)))
        s.sendall((json.dumps({'pid':os.getpid(),'text':rows[0]['text']})+'\n').encode())
        s.recv(1)
        s.close()
        print(json.dumps([{'tokens':3,'offsets':[[0,1],[1,2],[2,3]]} for row in rows]),flush=True)
    else:
        print(json.dumps([{'tokens':len(row['text'].split())+2} for row in rows]),flush=True)
`, python)
	if err := os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}

	const revision = "914f7f89142e33e7"
	const sourceRevision = revision + "7833254d9c9b90c3cef7303b"
	var gotMu sync.Mutex
	var gotInputs []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":          "ok",
				"model":           "google/embeddinggemma-2",
				"model_revision":  revision,
				"source_revision": sourceRevision,
				"dimensions":      8,
			})
			return
		}
		var body struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotMu.Lock()
		gotInputs = append(gotInputs, body.Input...)
		gotMu.Unlock()
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0,0,0,0,0,0,0]}]}`))
	}))
	defer server.Close()

	c := testConfig("openai", server.URL)
	c.Model = "google/embeddinggemma-2"
	c.Revision = revision
	c.QueryPrefix = "task: search result | query: "
	c.MaxTokens = 16
	c.Tokenizer = &tokenizerConfiguration{
		Python: script,
		Model:  controlAddr,
		SHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	c.TokenizerProcesses = 2

	i := newIngester(c, "fake-key", slog.New(slog.DiscardHandler))
	tok, ok := i.tokenizer.(*localTokenizer)
	if !ok {
		t.Fatalf("tokenizer = %T, want *localTokenizer", i.tokenizer)
	}
	t.Cleanup(tok.Close)
	<-tok.ready

	type heldConn struct {
		net.Conn
		PID  int
		Text string
	}
	entered := make(chan heldConn, 4)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			var payload struct {
				PID  int    `json:"pid"`
				Text string `json:"text"`
			}
			if json.NewDecoder(conn).Decode(&payload) != nil {
				_ = conn.Close()
				continue
			}
			entered <- heldConn{Conn: conn, PID: payload.PID, Text: payload.Text}
		}
	}()

	// Saturate all ingestion tokenizer slots and hold them blocked at the barrier.
	ingestDone := make(chan error, c.TokenizerProcesses)
	for n := range c.TokenizerProcesses {
		go func(n int) {
			_, err := i.tokenizer.Encode(t.Context(), []tokenInput{{Text: fmt.Sprintf("bulk-doc-%d", n), Special: false}})
			ingestDone <- err
		}(n)
	}
	held := make([]heldConn, 0, c.TokenizerProcesses)
	for range c.TokenizerProcesses {
		select {
		case h := <-entered:
			held = append(held, h)
		case <-time.After(3 * time.Second):
			t.Fatal("ingestion tokenizer slots did not saturate")
		}
	}
	defer func() {
		for _, h := range held {
			_, _ = h.Write([]byte("r"))
			_ = h.Close()
		}
	}()

	// 1. Remote-provider EmbedQuery must complete immediately while all
	//    ingestion tokenizer slots remain blocked.
	vec, err := i.EmbedQuery(t.Context(), queryRequest(c, "renewable energy"))
	if err != nil || len(vec) != 8 {
		t.Fatalf("remote EmbedQuery while ingestion saturated: vec=%v err=%v", vec, err)
	}

	// 2. Local ONNX query encoder path must also complete immediately while all
	//    ingestion tokenizer slots remain blocked.
	if err := i.localQueries(t.Context(), server.URL+"/v1"); err != nil {
		t.Fatalf("localQueries: %v", err)
	}
	vec, err = i.EmbedQuery(t.Context(), queryRequest(c, "battery storage"))
	if err != nil || len(vec) != 8 {
		t.Fatalf("local EmbedQuery while ingestion saturated: vec=%v err=%v", vec, err)
	}

	// 3. Oversized query must still be refused with terminal query_limit via
	//    the dedicated query tokenizer lane.
	_, err = i.EmbedQuery(t.Context(), queryRequest(c, strings.Repeat("word ", 20)))
	var refusal *quivrplugin.IngestError
	if !errors.As(err, &refusal) || refusal.Code != "query_limit" || refusal.Retryable {
		t.Fatalf("oversized query err = %v, want terminal query_limit", err)
	}

	// Verify exact EmbeddingGemma 2 query prefix on both completed queries.
	gotMu.Lock()
	inputs := append([]string(nil), gotInputs...)
	gotMu.Unlock()
	wantInputs := []string{
		"task: search result | query: renewable energy",
		"task: search result | query: battery storage",
	}
	if len(inputs) != len(wantInputs) || inputs[0] != wantInputs[0] || inputs[1] != wantInputs[1] {
		t.Fatalf("query inputs = %q, want %q", inputs, wantInputs)
	}

	// Confirm the ingestion tokenizer slots are still held (neither finished early).
	select {
	case err := <-ingestDone:
		t.Fatalf("ingestion slot unexpectedly completed before release: %v", err)
	default:
	}

	// Release held ingestion slots and verify they complete cleanly.
	for _, h := range held {
		if _, err := h.Write([]byte("r")); err != nil {
			t.Fatal(err)
		}
		_ = h.Close()
	}
	held = nil
	for range c.TokenizerProcesses {
		select {
		case err := <-ingestDone:
			if err != nil {
				t.Fatalf("released ingestion encode failed: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("released ingestion encode did not complete")
		}
	}
}
