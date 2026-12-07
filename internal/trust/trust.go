// Package trust owns the NEAR AI SDK client and decides when a model may
// receive a prompt: gateway and model attestation, the model allowlist, image
// provenance, background re-verification and response receipts.
package trust

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	nearai "github.com/nearai/inference-sdk/go"

	"github.com/SandyJackson/near-ai-proxy/internal/policy"
	"github.com/SandyJackson/near-ai-proxy/internal/provenance"
)

var (
	// ErrNotVerified means the model has never passed verification in this
	// process, for example while startup verification is still running.
	ErrNotVerified = errors.New("model not verified yet")
	// ErrVerification marks a failure to verify an attestation, policy or
	// provenance, as opposed to a transport or API failure.
	ErrVerification = errors.New("verification failed")
)

// Provenance modes.
const (
	ProvenanceEnforce = "enforce"
	ProvenanceLog     = "log"
)

type Options struct {
	APIKey     string // empty is allowed for verify-only use
	Models     []string
	Provenance string // ProvenanceEnforce or ProvenanceLog
	Checker    *provenance.Checker
	// TTL is how long a verification is trusted. Refresh runs at 80% of it.
	TTL             time.Duration
	DisableReceipts bool
	Logger          *slog.Logger
}

// Trust is safe for concurrent use.
type Trust struct {
	opts   Options
	client *nearai.InferenceClient
	log    *slog.Logger

	mu     sync.RWMutex
	models map[string]*modelState
}

type modelState struct {
	verification *Verification
	lastErr      string
	lastAttempt  time.Time
}

func New(o Options) (*Trust, error) {
	if len(o.Models) == 0 {
		return nil, errors.New("no models allowlisted")
	}
	if o.Provenance != ProvenanceEnforce && o.Provenance != ProvenanceLog {
		return nil, fmt.Errorf("unknown provenance mode %q", o.Provenance)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	t := &Trust{opts: o, log: o.Logger, models: map[string]*modelState{}}
	for _, m := range o.Models {
		t.models[m] = &modelState{}
	}
	ttl := o.TTL
	var responseTTL *time.Duration
	if o.DisableReceipts {
		zero := time.Duration(0)
		responseTTL = &zero
	}
	client, err := nearai.NewInferenceClient(nearai.InferenceOptions{
		ClientOptions:    nearai.ClientOptions{APIKey: o.APIKey},
		E2EE:             true,
		E2EEVersion:      nearai.E2EEVersion4,
		AttestationTTL:   &ttl,
		ResponseTTL:      responseTTL,
		DeploymentPolicy: t.admit,
		ModelVerification: nearai.VerificationOptions{
			Policy: nearai.AttestationPolicy{RequireGPUEvidence: true},
		},
	})
	if err != nil {
		return nil, err
	}
	t.client = client
	return t, nil
}

// admit is the SDK DeploymentPolicy: it runs for every model replica after
// its quote and GPU evidence have been verified.
func (t *Trust) admit(ctx context.Context, model string, d nearai.MeasuredDeployment) error {
	if !slices.Contains(t.opts.Models, model) {
		return fmt.Errorf("model %q is not allowlisted", model)
	}
	dep, err := t.opts.Checker.Check(ctx, d)
	if err == nil {
		return nil
	}
	if t.opts.Provenance == ProvenanceLog {
		t.log.Warn("image provenance check failed (not enforced)", "model", model, "compose_file", dep.ComposeFile, "err", Describe(err))
		return nil
	}
	return err
}

// Verify verifies model now, replacing the cached verification on success.
// On failure the previous verification stays in force until it expires, after
// which the SDK re-verifies inline on the next request and fails closed.
func (t *Trust) Verify(ctx context.Context, model string) (Verification, error) {
	st, ok := t.models[model]
	if !ok {
		return Verification{}, fmt.Errorf("%w: model %q is not allowlisted", ErrVerification, model)
	}
	res, err := t.client.VerifyWithOptions(ctx, model, nearai.VerifyOptions{ForceRefresh: true})
	t.mu.Lock()
	defer t.mu.Unlock()
	st.lastAttempt = time.Now()
	if err != nil {
		st.lastErr = Describe(err)
		return Verification{}, classify(err)
	}
	v := newVerification(model, res, t.opts.TTL, t.opts.Provenance)
	st.verification = &v
	st.lastErr = ""
	return v, nil
}

// Ready reports whether model has passed verification in this process.
func (t *Trust) Ready(model string) error {
	t.mu.RLock()
	defer t.mu.RUnlock()
	st, ok := t.models[model]
	if !ok || st.verification == nil {
		return ErrNotVerified
	}
	return nil
}

// Healthy reports whether every allowlisted model has an unexpired verification.
func (t *Trust) Healthy() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	now := time.Now()
	for _, st := range t.models {
		if st.verification == nil || !now.Before(st.verification.ExpiresAt) {
			return false
		}
	}
	return true
}

// ChatURL is the gateway Chat Completions URL that RoundTrip accepts.
func (t *Trust) ChatURL() string { return t.client.BaseURL() + "chat/completions" }

// RoundTrip sends a Chat Completions request through the SDK, which verifies
// (or reuses a fresh verification), pins TLS to the attested gateway key and
// encrypts the body to the attested model key. Responses arrive decrypted.
func (t *Trust) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.client.RoundTrip(req)
	if err != nil {
		return nil, classify(err)
	}
	return resp, nil
}

// VerifyReceipt verifies the signed receipt of a completion that went through
// RoundTrip and returns its signature kind (provider_tee for model receipts).
func (t *Trust) VerifyReceipt(ctx context.Context, id string) (string, error) {
	res, err := t.client.VerifyResponse(ctx, id)
	if err != nil {
		return "", classify(err)
	}
	return res.SignatureKind, nil
}

// Run verifies every model until each succeeds, then re-verifies them before
// their verification expires. It returns when ctx is done.
func (t *Trust) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, m := range t.opts.Models {
		wg.Go(func() { t.keepVerified(ctx, m) })
	}
	wg.Wait()
}

func (t *Trust) keepVerified(ctx context.Context, model string) {
	const minRetry, maxRetry = 15 * time.Second, 5 * time.Minute
	retry := minRetry
	for {
		start := time.Now()
		v, err := t.Verify(ctx, model)
		var wait time.Duration
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			t.log.Error("verification failed", "model", model, "err", Describe(err), "retry_in", retry)
			wait, retry = retry, min(retry*2, maxRetry)
		} else {
			t.log.Info("verified", "model", model, "gateway_tcb", v.Gateway.TCBStatus,
				"replicas", len(v.Replicas), "took", time.Since(start).Round(time.Millisecond), "expires_at", v.ExpiresAt)
			wait, retry = t.opts.TTL*8/10, minRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (t *Trust) Close() error { return t.client.Close() }

// classify wraps SDK verification failures in ErrVerification.
func classify(err error) error {
	var e *nearai.Error
	// "api.*" codes are HTTP, transport or input failures; every other SDK
	// code (attestation, quote, gpu, policy, provenance, e2ee) is a failure to
	// establish trust.
	if errors.As(err, &e) && !strings.HasPrefix(e.Code, "api.") {
		return fmt.Errorf("%w: %s", ErrVerification, Describe(err))
	}
	if errors.Is(err, policy.ErrNoComposeManager) || errors.Is(err, policy.ErrNoManagerStart) || errors.Is(err, policy.ErrNoProxyDeployment) {
		return fmt.Errorf("%w: %s", ErrVerification, Describe(err))
	}
	return err
}

// Describe expands SDK errors, which print only their code, into code,
// details and cause.
func Describe(err error) string {
	var e *nearai.Error
	if errors.As(err, &e) {
		s := e.Code
		if len(e.Details) > 0 {
			s += fmt.Sprintf(" %v", e.Details)
		}
		if e.Cause != nil {
			s += ": " + Describe(e.Cause)
		}
		return s
	}
	return err.Error()
}
