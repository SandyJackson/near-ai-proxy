package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SandyJackson/near-ai-proxy/internal/trust"
)

const model = "z-ai/glm-5.3-flash"

// fakeUpstream stands in for the verified NEAR path.
type fakeUpstream struct {
	mu            sync.Mutex
	ready         error
	healthy       bool
	respond       func(*http.Request) (*http.Response, error)
	verifyReceipt func(context.Context, string) (string, error)
	requests      []*http.Request
	bodies        []string
	receipts      chan string
}

func newFake() *fakeUpstream {
	return &fakeUpstream{healthy: true, receipts: make(chan string, 10), respond: jsonResponse(`{"id":"chatcmpl-1","choices":[]}`)}
}

func (f *fakeUpstream) Ready(string) error { return f.ready }
func (f *fakeUpstream) Healthy() bool      { return f.healthy }
func (f *fakeUpstream) ChatURL() string    { return "https://gateway.test/v1/chat/completions" }
func (f *fakeUpstream) RoundTrip(r *http.Request) (*http.Response, error) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.bodies = append(f.bodies, string(b))
	f.mu.Unlock()
	return f.respond(r)
}
func (f *fakeUpstream) VerifyReceipt(ctx context.Context, id string) (string, error) {
	if f.verifyReceipt != nil {
		return f.verifyReceipt(ctx, id)
	}
	f.receipts <- id
	return "provider_tee", nil
}
func (f *fakeUpstream) Document() map[string]trust.ModelStatus {
	return map[string]trust.ModelStatus{model: {Verification: &trust.Verification{Model: model}}}
}

func (f *fakeUpstream) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func jsonResponse(body string) func(*http.Request) (*http.Response, error) {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

func newServer(t *testing.T, f *fakeUpstream) (*Server, *httptest.Server) {
	t.Helper()
	ts := httptest.NewUnstartedServer(nil)
	s := New(f, Options{Listen: ts.Listener.Addr().String(), Models: []string{model}, Receipts: true,
		Logger: slog.New(slog.DiscardHandler)})
	ts.Config.Handler = s
	ts.Start()
	t.Cleanup(ts.Close)
	return s, ts
}

func post(t *testing.T, ts *httptest.Server, path, body string, header ...string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		if header[i] == "Host" {
			req.Host = header[i+1] // the client ignores a Host header
			continue
		}
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func errorCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var e struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatal(err)
	}
	return e.Error.Code
}

func chatBody(extra string) string {
	return fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]%s}`, model, extra)
}

func TestChatCompletionRelayedAndReceiptChecked(t *testing.T) {
	f := newFake()
	_, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(`,"tools":[{"type":"function"}]`), "Authorization", "Bearer dummy-client-key")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "chatcmpl-1") {
		t.Errorf("body %s", b)
	}
	if got := f.requests[0].Header.Get("Authorization"); got != "" {
		t.Errorf("client Authorization forwarded: %q", got)
	}
	if !strings.Contains(f.bodies[0], `"tools":[{"type":"function"}]`) {
		t.Errorf("request body not passed through: %s", f.bodies[0])
	}
	if f.requests[0].URL.String() != f.ChatURL() {
		t.Errorf("sent to %s", f.requests[0].URL)
	}
	select {
	case id := <-f.receipts:
		if id != "chatcmpl-1" {
			t.Errorf("receipt for %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Error("receipt not verified")
	}
}

func TestStreamingRelaysEventsAsTheyArrive(t *testing.T) {
	f := newFake()
	pr, pw := io.Pipe()
	f.respond = func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
	}
	s, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(`,"stream":true`))

	fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-s\",\"choices\":[{\"delta\":{\"content\":\"1\"}}]}\n\n")
	r := bufio.NewReader(resp.Body)
	first, err := r.ReadString('\n')
	if err != nil || !strings.Contains(first, `"content":"1"`) {
		t.Fatalf("first event not delivered before stream end: %q %v", first, err)
	}
	fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-s\",\"choices\":[{\"delta\":{\"content\":\"2\"}}]}\n\ndata: [DONE]\n\n")
	pw.Close()
	rest, _ := io.ReadAll(r)
	if !strings.Contains(string(rest), `"content":"2"`) || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") {
		t.Errorf("rest of stream: %q", rest)
	}
	select {
	case id := <-f.receipts:
		if id != "chatcmpl-s" {
			t.Errorf("receipt for %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Error("receipt not verified after stream")
	}
	s.WaitReceipts(context.Background())
}

func TestRefusals(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		body   string
		setup  func(*fakeUpstream)
		status int
		code   string
	}{
		{"model not allowlisted", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`, nil, 403, "model_not_allowed"},
		{"responses api", "/v1/responses", chatBody(""), nil, 404, "unsupported_endpoint"},
		{"embeddings", "/v1/embeddings", chatBody(""), nil, 404, "unsupported_endpoint"},
		{"invalid json", "/v1/chat/completions", `{not json`, nil, 400, "invalid_request"},
		{"missing model", "/v1/chat/completions", `{"messages":[]}`, nil, 400, "invalid_request"},
		{"too large", "/v1/chat/completions", `{"model":"` + strings.Repeat("x", maxRequestBytes) + `"}`, nil, 400, "invalid_request"},
		{"not verified yet", "/v1/chat/completions", chatBody(""), func(f *fakeUpstream) { f.ready = trust.ErrNotVerified }, 503, "not_verified"},
		{"verification fails", "/v1/chat/completions", chatBody(""), func(f *fakeUpstream) {
			f.respond = func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("%w: quote.invalid", trust.ErrVerification)
			}
		}, 502, "verification_failed"},
		{"upstream down", "/v1/chat/completions", chatBody(""), func(f *fakeUpstream) {
			f.respond = func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }
		}, 502, "upstream_failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			if tt.setup != nil {
				tt.setup(f)
			}
			_, ts := newServer(t, f)
			resp := post(t, ts, tt.path, tt.body)
			if resp.StatusCode != tt.status {
				t.Errorf("status %d, want %d", resp.StatusCode, tt.status)
			}
			if code := errorCode(t, resp); code != tt.code {
				t.Errorf("code %q, want %q", code, tt.code)
			}
			if tt.status < 500 && f.calls() != 0 {
				t.Error("refused request reached upstream")
			}
			select {
			case id := <-f.receipts:
				t.Errorf("receipt checked for failed request %q", id)
			default:
			}
		})
	}
}

func TestUpstreamErrorStatusIsRelayedWithoutReceipt(t *testing.T) {
	f := newFake()
	f.respond = func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"x","error":{"message":"slow down"}}`))}, nil
	}
	s, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(""))
	if resp.StatusCode != 429 {
		t.Errorf("status %d", resp.StatusCode)
	}
	s.WaitReceipts(context.Background())
	if len(f.receipts) != 0 {
		t.Error("receipt checked for error response")
	}
}

func TestModelsListsAllowlistOnly(t *testing.T) {
	_, ts := newServer(t, newFake())
	resp, err := ts.Client().Get(ts.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Data []struct{ ID string } `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&list)
	if len(list.Data) != 1 || list.Data[0].ID != model {
		t.Errorf("models %+v", list.Data)
	}
}

func TestHealthzReflectsVerification(t *testing.T) {
	f := newFake()
	_, ts := newServer(t, f)
	for _, healthy := range []bool{true, false} {
		f.healthy = healthy
		resp, err := ts.Client().Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := map[bool]int{true: 200, false: 503}[healthy]
		if resp.StatusCode != want {
			t.Errorf("healthy=%v: status %d, want %d", healthy, resp.StatusCode, want)
		}
	}
}

func TestVerificationDocument(t *testing.T) {
	_, ts := newServer(t, newFake())
	resp, err := ts.Client().Get(ts.URL + "/verification-document")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var doc struct {
		Models map[string]trust.ModelStatus `json:"models"`
	}
	json.NewDecoder(resp.Body).Decode(&doc)
	if doc.Models[model].Verification == nil {
		t.Errorf("document %+v", doc)
	}
}

func TestForeignHostRejected(t *testing.T) {
	f := newFake()
	_, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(""), "Host", "attacker.example:80")
	if resp.StatusCode != 403 || errorCode(t, resp) != "host_not_allowed" {
		t.Errorf("status %d", resp.StatusCode)
	}
	if f.calls() != 0 {
		t.Error("request reached upstream")
	}
}

func TestAllowedHosts(t *testing.T) {
	got := allowedHosts("127.0.0.1:3302")
	for _, h := range []string{"127.0.0.1:3302", "localhost:3302", "[::1]:3302"} {
		if !got[h] {
			t.Errorf("%s not allowed", h)
		}
	}
	if got["evil.test:3302"] || got["127.0.0.1:80"] {
		t.Error("foreign host allowed")
	}
	if got := allowedHosts("192.168.1.5:3302"); !got["192.168.1.5:3302"] || got["localhost:3302"] {
		t.Errorf("non-loopback bind: %v", got)
	}
}

func TestCrossOriginAndNonJSONRejected(t *testing.T) {
	f := newFake()
	_, ts := newServer(t, f)

	tests := []struct {
		name   string
		header []string
		status int
		code   string
	}{
		{"foreign origin", []string{"Origin", "https://evil.example"}, 403, "origin_not_allowed"},
		{"null origin", []string{"Origin", "null"}, 403, "origin_not_allowed"},
		{"cross-site fetch metadata", []string{"Sec-Fetch-Site", "cross-site"}, 403, "origin_not_allowed"},
		{"text/plain body", []string{"Content-Type", "text/plain"}, 415, "unsupported_media_type"},
		{"form body", []string{"Content-Type", "application/x-www-form-urlencoded"}, 415, "unsupported_media_type"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := post(t, ts, "/v1/chat/completions", chatBody(""), tt.header...)
			if resp.StatusCode != tt.status || errorCode(t, resp) != tt.code {
				t.Errorf("status %d, want %d (%s)", resp.StatusCode, tt.status, tt.code)
			}
		})
	}
	if f.calls() != 0 {
		t.Errorf("refused browser requests reached upstream (%d calls)", f.calls())
	}

	// Same-origin with application/json + charset is accepted.
	resp := post(t, ts, "/v1/chat/completions", chatBody(""),
		"Origin", ts.URL,
		"Content-Type", "application/json; charset=utf-8",
	)
	if resp.StatusCode != 200 {
		t.Errorf("same-origin json status %d, want 200", resp.StatusCode)
	}
}

type failWriter struct {
	header http.Header
	writes int
	err    error
}

func (w *failWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}
func (w *failWriter) WriteHeader(int) {}
func (w *failWriter) Write(p []byte) (int, error) {
	w.writes++
	return 0, w.err
}

func TestRelayStopsOnClientWriteError(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()

	go func() {
		fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\"}\n\n")
		// Keep the pipe open; relay must stop after the write error rather than blocking on the next read.
	}()

	resp := &http.Response{
		StatusCode: 200,
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
		Body:       pr,
	}
	w := &failWriter{err: errors.New("broken pipe")}
	id, err := relay(w, resp)
	if !errors.Is(err, w.err) {
		t.Fatalf("err = %v, want %v", err, w.err)
	}
	if id != "chatcmpl-1" || w.writes != 1 {
		t.Errorf("id=%q writes=%d, want chatcmpl-1 and 1 write", id, w.writes)
	}
}

func TestWaitReceiptsHonorsShutdownDeadline(t *testing.T) {
	f := newFake()
	started := make(chan struct{})
	canceled := make(chan struct{})
	f.verifyReceipt = func(ctx context.Context, _ string) (string, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return "", ctx.Err()
	}
	s, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(""))
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	s.WaitReceipts(ctx)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("WaitReceipts took %v, want prompt exit on deadline", elapsed)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Error("in-flight receipt check was not canceled when shutdown deadline expired")
	}
}

type errReader struct {
	first string
	sent  bool
	err   error
}

func (r *errReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, r.first), nil
	}
	return 0, r.err
}

func TestRelayErrorAbortsResponse(t *testing.T) {
	f := newFake()
	f.respond = func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body: io.NopCloser(&errReader{
				first: "data: {\"id\":\"chatcmpl-abort\"}\n\n",
				err:   errors.New("decrypt failed"),
			}),
		}, nil
	}
	s, ts := newServer(t, f)
	resp := post(t, ts, "/v1/chat/completions", chatBody(`,"stream":true`))
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("expected transport error after aborted stream, got clean EOF")
	}
	s.WaitReceipts(context.Background())
	if len(f.receipts) != 0 {
		t.Error("receipt checked for aborted stream")
	}
}
