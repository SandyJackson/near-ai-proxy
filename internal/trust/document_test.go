package trust

import (
	"testing"

	nearai "github.com/nearai/inference-sdk/go"
)

func TestNodeGPUEvidenceVerifiedOnly(t *testing.T) {
	tests := []struct {
		state string
		want  bool
	}{
		{"verified", true},
		{"not_provided", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := node(nearai.VerifiedAttestation{GPUEvidence: tt.state}).GPUEvidence; got != tt.want {
			t.Errorf("GPUEvidence=%q: got %v, want %v", tt.state, got, tt.want)
		}
	}
}
