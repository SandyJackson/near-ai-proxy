package trust

import (
	"time"

	nearai "github.com/nearai/inference-sdk/go"

	"github.com/SandyJackson/near-ai-proxy/internal/policy"
)

// Verification summarises one successful verification of a model.
type Verification struct {
	Model      string    `json:"model"`
	VerifiedAt time.Time `json:"verified_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Provenance string    `json:"provenance_mode"`
	Gateway    Node      `json:"gateway"`
	Replicas   []Node    `json:"replicas"`
}

// Node is one attested TEE: the gateway or a model replica.
type Node struct {
	InstanceID       string             `json:"instance_id,omitempty"`
	TCBStatus        string             `json:"tcb_status"`
	AdvisoryIDs      []string           `json:"advisory_ids,omitempty"`
	SigningPublicKey string             `json:"signing_public_key,omitempty"`
	TLSFingerprint   string             `json:"tls_spki_fingerprint,omitempty"`
	GPUEvidence      bool               `json:"gpu_evidence_verified,omitempty"`
	Deployment       *policy.Deployment `json:"proxy_deployment,omitempty"`
}

func newVerification(model string, r nearai.AttestationVerificationResult, ttl time.Duration, mode string) Verification {
	v := Verification{Model: model, VerifiedAt: r.VerifiedAt, ExpiresAt: r.VerifiedAt.Add(ttl), Provenance: mode}
	if r.Gateway != nil {
		v.Gateway = node(*r.Gateway)
	}
	for _, m := range r.Models {
		n := node(m)
		if _, dep, err := policy.Narrow(m.Deployment); err == nil {
			n.Deployment = &dep
		}
		v.Replicas = append(v.Replicas, n)
	}
	return v
}

func node(a nearai.VerifiedAttestation) Node {
	return Node{
		InstanceID:       a.InstanceID,
		TCBStatus:        a.TCBStatus,
		AdvisoryIDs:      a.AdvisoryIDs,
		SigningPublicKey: a.SigningPublicKey,
		TLSFingerprint:   a.SPKIFingerprint,
		GPUEvidence:      a.GPUEvidence == "verified",
	}
}

// ModelStatus is a model's entry in the verification document.
type ModelStatus struct {
	Verification *Verification `json:"verification"`
	LastError    string        `json:"last_error,omitempty"`
	LastAttempt  time.Time     `json:"last_attempt,omitzero"`
}

// Document returns the current verification state of every allowlisted model.
func (t *Trust) Document() map[string]ModelStatus {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]ModelStatus, len(t.models))
	for m, st := range t.models {
		out[m] = ModelStatus{Verification: st.verification, LastError: st.lastErr, LastAttempt: st.lastAttempt}
	}
	return out
}
