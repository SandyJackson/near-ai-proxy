package provenance

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	nearai "github.com/nearai/inference-sdk/go"

	"github.com/SandyJackson/near-ai-proxy/internal/policy"
)

func deployment(commit string) nearai.MeasuredDeployment {
	return nearai.MeasuredDeployment{ComposeManager: &nearai.VerifiedComposeManagerAttestation{
		Actions: []nearai.ComposeManagerAction{
			{"action": "compose_manager_started", "image": "nearaidev/compose-manager@sha256:aa"},
			{"action": "compose_up", "file": "prod/m.yaml", "commit": commit, "file_sha256": "bb", "services": []string{"proxy-m"}},
			{"action": "compose_up", "file": "prod/util.yaml", "commit": commit, "services": []string{"certbot-renew"}},
		},
	}}
}

type fakeVerifier struct {
	calls int
	err   error
	seen  []nearai.ComposeManagerAction
}

func (f *fakeVerifier) verify(_ context.Context, d nearai.MeasuredDeployment) error {
	f.calls++
	f.seen = d.ComposeManager.Actions
	return f.err
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newChecker(f *fakeVerifier, dir string) (*Checker, *clock) {
	clk := &clock{time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}
	c := NewChecker(f.verify, dir, 24*time.Hour)
	c.now = clk.now
	return c, clk
}

func TestCheckVerifiesNarrowedDeployment(t *testing.T) {
	f := &fakeVerifier{}
	c, _ := newChecker(f, "")
	dep, err := c.Check(context.Background(), deployment("c1"))
	if err != nil {
		t.Fatal(err)
	}
	if dep.ComposeFile != "prod/m.yaml" {
		t.Errorf("checked %q, want the proxy deployment", dep.ComposeFile)
	}
	if len(f.seen) != 2 || f.seen[1]["file"] != "prod/m.yaml" {
		t.Errorf("verifier saw %v, want manager start and proxy deployment only", f.seen)
	}
}

func TestCheckCachesSuccessAcrossCheckers(t *testing.T) {
	dir := t.TempDir()
	f := &fakeVerifier{}
	c, _ := newChecker(f, dir)
	for range 2 {
		if _, err := c.Check(context.Background(), deployment("c1")); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls != 1 {
		t.Errorf("verifier called %d times, want 1", f.calls)
	}

	// A new checker (a restart) reuses the on-disk result.
	f2 := &fakeVerifier{}
	c2, _ := newChecker(f2, dir)
	if _, err := c2.Check(context.Background(), deployment("c1")); err != nil {
		t.Fatal(err)
	}
	if f2.calls != 0 {
		t.Errorf("restarted checker called verifier %d times, want 0", f2.calls)
	}

	// A different deployment is a different key.
	if _, err := c2.Check(context.Background(), deployment("c2")); err != nil {
		t.Fatal(err)
	}
	if f2.calls != 1 {
		t.Errorf("new deployment: verifier called %d times, want 1", f2.calls)
	}
}

func TestCheckRechecksAfterTTL(t *testing.T) {
	f := &fakeVerifier{}
	c, clk := newChecker(f, t.TempDir())
	c.Check(context.Background(), deployment("c1"))
	clk.t = clk.t.Add(25 * time.Hour)
	c.Check(context.Background(), deployment("c1"))
	if f.calls != 2 {
		t.Errorf("verifier called %d times, want 2", f.calls)
	}
}

func TestCheckNeverCachesFailure(t *testing.T) {
	f := &fakeVerifier{err: errors.New("bad provenance")}
	c, _ := newChecker(f, t.TempDir())
	for range 2 {
		if _, err := c.Check(context.Background(), deployment("c1")); err == nil {
			t.Fatal("want error")
		}
	}
	if f.calls != 2 {
		t.Errorf("verifier called %d times, want 2", f.calls)
	}
}

func TestCorruptCacheFileFallsBackToLiveCheck(t *testing.T) {
	dir := t.TempDir()
	f := &fakeVerifier{}
	c, _ := newChecker(f, dir)
	c.Check(context.Background(), deployment("c1"))
	files, _ := filepath.Glob(filepath.Join(dir, "provenance-*.json"))
	if len(files) != 1 {
		t.Fatalf("want 1 cache file, got %v", files)
	}
	os.WriteFile(files[0], []byte("{not json"), 0o600)

	f2 := &fakeVerifier{}
	c2, _ := newChecker(f2, dir)
	if _, err := c2.Check(context.Background(), deployment("c1")); err != nil {
		t.Fatal(err)
	}
	if f2.calls != 1 {
		t.Errorf("verifier called %d times, want 1", f2.calls)
	}
}

func TestCheckFailsClosedWithoutProxyDeployment(t *testing.T) {
	f := &fakeVerifier{}
	c, _ := newChecker(f, "")
	d := deployment("c1")
	d.ComposeManager.Actions = d.ComposeManager.Actions[:1]
	if _, err := c.Check(context.Background(), d); !errors.Is(err, policy.ErrNoProxyDeployment) {
		t.Errorf("err = %v, want ErrNoProxyDeployment", err)
	}
	if f.calls != 0 {
		t.Error("verifier should not be called")
	}
}
