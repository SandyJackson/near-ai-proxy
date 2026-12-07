// Package server is the local OpenAI-compatible HTTP surface. It forwards
// only Chat Completions for allowlisted models, through an Upstream that
// verifies and encrypts, and refuses everything else.
package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/SandyJackson/near-ai-proxy/internal/trust"
)

const maxRequestBytes = 16 << 20

// Upstream is the verified path to NEAR AI; *trust.Trust implements it.
type Upstream interface {
	// Ready returns trust.ErrNotVerified until model has been verified.
	Ready(model string) error
	Healthy() bool
	ChatURL() string
	// RoundTrip verifies, encrypts and sends a Chat Completions request and
	// returns the decrypted response. Verification failures wrap
	// trust.ErrVerification.
	RoundTrip(*http.Request) (*http.Response, error)
	VerifyReceipt(ctx context.Context, completionID string) (kind string, err error)
	Document() map[string]trust.ModelStatus
}

type Options struct {
	Listen   string // listen address, used for the Host guard
	Models   []string
	Receipts bool
	Logger   *slog.Logger
}

type Server struct {
	up             Upstream
	opts           Options
	log            *slog.Logger
	allowed        map[string]bool
	mux            *http.ServeMux
	receiptBase    context.Context
	cancelReceipts context.CancelFunc
	receipts       sync.WaitGroup
}

func New(up Upstream, o Options) *Server {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	receiptBase, cancelReceipts := context.WithCancel(context.Background())
	s := &Server{
		up:             up,
		opts:           o,
		log:            o.Logger,
		allowed:        allowedHosts(o.Listen),
		mux:            http.NewServeMux(),
		receiptBase:    receiptBase,
		cancelReceipts: cancelReceipts,
	}
	s.mux.HandleFunc("POST /v1/chat/completions", s.chat)
	s.mux.HandleFunc("GET /v1/models", s.models)
	s.mux.HandleFunc("GET /verification-document", s.document)
	s.mux.HandleFunc("GET /healthz", s.healthz)
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "unsupported_endpoint",
			"near-ai-proxy only forwards POST /v1/chat/completions, so that every request is end-to-end encrypted")
	})
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.allowed[strings.ToLower(r.Host)] {
		writeError(w, http.StatusForbidden, "host_not_allowed", "Host header does not match the proxy's listen address")
		return
	}
	if !s.originAllowed(r) {
		writeError(w, http.StatusForbidden, "origin_not_allowed", "cross-origin browser requests are not allowed")
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) originAllowed(r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil &&
		(u.Scheme == "http" || u.Scheme == "https") &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" &&
		s.allowed[strings.ToLower(u.Host)]
}

// WaitReceipts waits until in-flight receipt checks finish or ctx is done.
// If ctx expires first, outstanding receipt checks are canceled.
func (s *Server) WaitReceipts(ctx context.Context) {
	defer s.cancelReceipts()
	if ctx.Err() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		s.receipts.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) chat(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body is unreadable or larger than 16 MiB")
		return
	}
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object with a model field")
		return
	}
	if !slices.Contains(s.opts.Models, req.Model) {
		writeError(w, http.StatusForbidden, "model_not_allowed",
			fmt.Sprintf("model %q is not in the TEE allowlist (%s)", req.Model, strings.Join(s.opts.Models, ", ")))
		return
	}
	if err := s.up.Ready(req.Model); err != nil {
		writeError(w, http.StatusServiceUnavailable, "not_verified", "the model's TEE has not been verified yet; retry shortly")
		return
	}

	out, err := http.NewRequestWithContext(r.Context(), http.MethodPost, s.up.ChatURL(), bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	// No client headers are forwarded: the upstream sets the NEAR API key and
	// the E2EE headers itself.
	out.Header.Set("Content-Type", "application/json")
	resp, err := s.up.RoundTrip(out)
	if err != nil {
		s.upstreamError(w, req.Model, err)
		return
	}
	defer resp.Body.Close()

	for _, h := range []string{"Content-Type", "Cache-Control"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	id, relayErr := relay(w, resp)
	s.log.Info("chat", "model", req.Model, "stream", req.Stream, "status", resp.StatusCode, "id", id,
		"duration", time.Since(start).Round(time.Millisecond))
	if relayErr != nil {
		s.log.Warn("response relay ended early", "model", req.Model, "id", id, "err", relayErr)
		panic(http.ErrAbortHandler)
	}
	if s.opts.Receipts && id != "" && resp.StatusCode < 300 {
		s.receipts.Go(func() { s.checkReceipt(id) })
	}
}

func (s *Server) upstreamError(w http.ResponseWriter, model string, err error) {
	if errors.Is(err, trust.ErrVerification) {
		s.log.Error("verification failed; request not sent", "model", model, "err", err)
		writeError(w, http.StatusBadGateway, "verification_failed", "refusing to send: "+err.Error())
		return
	}
	s.log.Error("upstream request failed", "model", model, "err", trust.Describe(err))
	writeError(w, http.StatusBadGateway, "upstream_failed", "upstream request failed: "+trust.Describe(err))
}

// relay copies the decrypted response to the client, flushing after each SSE
// event, and returns the completion ID it saw.
func relay(w http.ResponseWriter, resp *http.Response) (string, error) {
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, err := io.ReadAll(resp.Body)
		if _, werr := w.Write(b); err == nil && werr != nil {
			err = werr
		}
		var c struct {
			ID string `json:"id"`
		}
		json.Unmarshal(b, &c)
		return c.ID, err
	}
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush() // send headers before the first event arrives
	}
	var id string
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if id == "" {
			id = eventID(line)
		}
		if _, err := w.Write(line); err != nil {
			return id, err
		}
		if _, err := w.Write([]byte("\n")); err != nil {
			return id, err
		}
		if len(line) == 0 && flusher != nil {
			flusher.Flush()
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
	return id, sc.Err()
}

func eventID(line []byte) string {
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return ""
	}
	var c struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &c) != nil {
		return ""
	}
	return c.ID
}

func (s *Server) checkReceipt(id string) {
	ctx, cancel := context.WithTimeout(s.receiptBase, time.Minute)
	defer cancel()
	kind, err := s.up.VerifyReceipt(ctx, id)
	if err != nil {
		s.log.Warn("receipt verification failed", "id", id, "err", trust.Describe(err))
		return
	}
	s.log.Info("receipt verified", "id", id, "kind", kind)
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	data := make([]model, 0, len(s.opts.Models))
	for _, m := range s.opts.Models {
		data = append(data, model{ID: m, Object: "model", OwnedBy: "nearai"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) document(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"models": s.up.Document()})
}

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if !s.up.Healthy() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unverified"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// allowedHosts returns the Host header values accepted for listen, which
// blocks DNS-rebinding requests from web pages.
func allowedHosts(listen string) map[string]bool {
	allowed := map[string]bool{strings.ToLower(listen): true}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return allowed
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() || host == "localhost" {
		for _, h := range []string{"localhost", "127.0.0.1", "[::1]"} {
			allowed[h+":"+port] = true
		}
	}
	return allowed
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"message": msg, "type": "near_ai_proxy_error", "code": code,
	}})
}
