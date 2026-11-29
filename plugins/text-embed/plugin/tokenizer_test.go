package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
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
	}
	out, err := encodeBatch(t.Context(), tok, inputs)
	if err != nil {
		t.Fatalf("encodeBatch: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("len(out) = %d, want 2", len(out))
	}
	if out[0].Tokens <= 0 || len(out[0].Offsets) != out[0].Tokens {
		t.Fatalf("non-special row must return full offsets: %+v", out[0])
	}
	if out[1].Tokens <= 0 || len(out[1].Offsets) != 0 {
		t.Fatalf("special row must omit offsets: %+v", out[1])
	}

	// Verify byteCounter also omits offsets on Special=true rows.
	bcOut, err := (byteCounter{}).Encode(t.Context(), inputs)
	if err != nil {
		t.Fatalf("byteCounter.Encode: %v", err)
	}
	if bcOut[1].Tokens != len(inputs[1].Text)+specialTokens || len(bcOut[1].Offsets) != 0 {
		t.Fatalf("byteCounter special row: %+v", bcOut[1])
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
		for _, special := range []bool{false, true} {
			in := tokenInput{Text: s, Special: special}
			raw, err := json.Marshal(in)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if got := tokenInputJSONSize(in); got != len(raw) {
				t.Fatalf("tokenInputJSONSize(%q, %v) = %d, want %d (raw=%q)", s, special, got, len(raw), raw)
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
