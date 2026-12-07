// Package provenance checks, via Sigstore, that a model node's inference-proxy
// and Compose Manager images were built by NEAR's GitHub workflows, and caches
// successful checks on disk.
package provenance

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	nearai "github.com/nearai/inference-sdk/go"

	"github.com/SandyJackson/near-ai-proxy/internal/policy"
)

// Image build policies. policyID must change whenever these do, so that cached
// results for an older policy are not reused.
const policyID = "v1:vllm-proxy-rs=nearai/inference-proxy/build.yml;compose-manager=nearai/compose-manager/build.yml"

var (
	imagePolicies = map[string]nearai.ImageProvenancePolicy{
		"nearaidev/vllm-proxy-rs": {Repository: "nearai/inference-proxy", Workflow: ".github/workflows/build.yml"},
	}
	managerPolicy = nearai.ComposeManagerImagePolicy{
		ImageRepository: "nearaidev/compose-manager",
		Build:           nearai.ImageProvenancePolicy{Repository: "nearai/compose-manager", Workflow: ".github/workflows/build.yml"},
	}
)

// VerifyFunc checks the provenance of a narrowed deployment (see policy.Narrow).
type VerifyFunc func(ctx context.Context, d nearai.MeasuredDeployment) error

// SDKVerifier returns the production VerifyFunc. It fetches the compose file
// from GitHub at the attested commit, checks its hash against the action log,
// and verifies each image's Sigstore build provenance. githubToken is optional
// and raises GitHub's API rate limit.
func SDKVerifier(githubToken string) VerifyFunc {
	opts := nearai.ComposeManagerDeploymentImageProvenanceOptions{
		ProvenanceOptions:         nearai.ProvenanceOptions{GitHubToken: githubToken},
		ComposeManagerImagePolicy: managerPolicy,
	}
	return func(ctx context.Context, d nearai.MeasuredDeployment) error {
		return nearai.VerifyComposeManagerDeploymentImageProvenance(ctx, d, imagePolicies, opts)
	}
}

// Checker verifies provenance and remembers successes for ttl, in memory and,
// when dir is set, on disk. Failures are never cached.
type Checker struct {
	verify VerifyFunc
	dir    string
	ttl    time.Duration
	now    func() time.Time

	mu  sync.Mutex
	mem map[string]time.Time
}

func NewChecker(verify VerifyFunc, dir string, ttl time.Duration) *Checker {
	return &Checker{verify: verify, dir: dir, ttl: ttl, now: time.Now, mem: map[string]time.Time{}}
}

type entry struct {
	VerifiedAt time.Time         `json:"verified_at"`
	Deployment policy.Deployment `json:"deployment"`
}

// Check narrows d to its inference-proxy deployment and verifies that
// deployment's provenance, using a cached success when one is fresh. It
// returns the deployment it checked.
func (c *Checker) Check(ctx context.Context, d nearai.MeasuredDeployment) (policy.Deployment, error) {
	narrowed, dep, err := policy.Narrow(d)
	if err != nil {
		return dep, err
	}
	key := cacheKey(dep)
	if c.cached(key) {
		return dep, nil
	}
	if err := c.verify(ctx, narrowed); err != nil {
		return dep, err
	}
	c.store(key, dep)
	return dep, nil
}

func cacheKey(d policy.Deployment) string {
	b, _ := json.Marshal(struct {
		Policy     string
		Deployment policy.Deployment
	}{policyID, d})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (c *Checker) fresh(at time.Time) bool {
	age := c.now().Sub(at)
	return age >= 0 && age < c.ttl
}

func (c *Checker) cached(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if at, ok := c.mem[key]; ok && c.fresh(at) {
		return true
	}
	if c.dir == "" {
		return false
	}
	raw, err := os.ReadFile(c.path(key))
	if err != nil {
		return false
	}
	var e entry
	if json.Unmarshal(raw, &e) != nil || !c.fresh(e.VerifiedAt) {
		return false
	}
	c.mem[key] = e.VerifiedAt
	return true
}

func (c *Checker) store(key string, d policy.Deployment) {
	at := c.now()
	c.mu.Lock()
	c.mem[key] = at
	c.mu.Unlock()
	if c.dir == "" {
		return
	}
	// A failed write only costs a repeat lookup later.
	_ = c.write(key, entry{VerifiedAt: at, Deployment: d})
}

func (c *Checker) write(key string, e entry) error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.dir, key+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), c.path(key))
}

func (c *Checker) path(key string) string {
	return filepath.Join(c.dir, fmt.Sprintf("provenance-%s.json", key))
}
