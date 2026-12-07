package trust

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/SandyJackson/near-ai-proxy/internal/provenance"
)

// TestLive verifies z-ai/glm-5.3-flash against the real NEAR AI Cloud and
// sends one end-to-end encrypted chat. Opt in with NEAR_PROXY_LIVE=1 and
// NEARAI_API_KEY; GITHUB_TOKEN avoids GitHub API rate limits.
func TestLive(t *testing.T) {
	key := os.Getenv("NEARAI_API_KEY")
	if os.Getenv("NEAR_PROXY_LIVE") != "1" || key == "" {
		t.Skip("set NEAR_PROXY_LIVE=1 and NEARAI_API_KEY to run")
	}
	const model = "z-ai/glm-5.3-flash"
	tr, err := New(Options{
		APIKey:     key,
		Models:     []string{model},
		Provenance: ProvenanceEnforce,
		Checker:    provenance.NewChecker(provenance.SDKVerifier(os.Getenv("GITHUB_TOKEN")), "", time.Hour),
		TTL:        time.Hour,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	v, err := tr.Verify(ctx, model)
	if err != nil {
		t.Fatal(Describe(err))
	}
	if len(v.Replicas) == 0 {
		t.Fatal("no model replicas verified")
	}

	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "Reply with the word ok."}},
		"max_tokens": 200,
	})
	req, _ := http.NewRequestWithContext(ctx, "POST", tr.ChatURL(), bytes.NewReader(body))
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(Describe(err))
	}
	defer resp.Body.Close()
	var c struct{ ID string }
	if err := json.NewDecoder(resp.Body).Decode(&c); err != nil || resp.StatusCode != 200 {
		t.Fatalf("status %d, decode %v", resp.StatusCode, err)
	}
	kind, err := tr.VerifyReceipt(ctx, c.ID)
	if err != nil {
		t.Fatal(Describe(err))
	}
	if kind != "provider_tee" {
		t.Errorf("receipt kind %q, want provider_tee", kind)
	}
}
