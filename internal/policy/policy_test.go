package policy

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	nearai "github.com/nearai/inference-sdk/go"
)

// testdata/glm-5.3-flash-actions.json holds the Compose Manager action logs of
// both z-ai/glm-5.3-flash replicas from a live NEAR attestation report
// (2026-12-07). Replica 0's latest compose_up is a certbot renewal; replica 1's
// is an nginx-only restart. Neither is the inference-proxy deployment.
func loadReplicas(t *testing.T) [][]nearai.ComposeManagerAction {
	t.Helper()
	raw, err := os.ReadFile("testdata/glm-5.3-flash-actions.json")
	if err != nil {
		t.Fatal(err)
	}
	var replicas [][]nearai.ComposeManagerAction
	if err := json.Unmarshal(raw, &replicas); err != nil {
		t.Fatal(err)
	}
	return replicas
}

func deployment(actions []nearai.ComposeManagerAction) nearai.MeasuredDeployment {
	return nearai.MeasuredDeployment{ComposeManager: &nearai.VerifiedComposeManagerAttestation{Actions: actions}}
}

func TestNarrowSelectsProxyDeploymentFromLiveLogs(t *testing.T) {
	const manager = "nearaidev/compose-manager@sha256:ae4332fdb0bfccf6410bc153a58d0b72a596a989cbb98fd5b6461fe32e079814"
	tests := []struct {
		name string
		want Deployment
	}{
		{"latest action is certbot renewal", Deployment{
			ManagerImage: manager,
			ComposeFile:  "prod/glm-5.3-flash-vllm-pd2x2.yaml",
			Commit:       "4a1236e4fdf919345b42071597a4c0e907fc544e",
			Services:     []string{"proxy-glm53"},
		}},
		{"latest action is nginx restart", Deployment{
			ManagerImage: manager,
			ComposeFile:  "prod/pack-small-models.yaml",
			Commit:       "4a1236e4fdf919345b42071597a4c0e907fc544e",
		}},
	}
	for i, replica := range loadReplicas(t) {
		tt := tests[i]
		t.Run(tt.name, func(t *testing.T) {
			narrowed, got, err := Narrow(deployment(replica))
			if err != nil {
				t.Fatal(err)
			}
			if got.ManagerImage != tt.want.ManagerImage || got.ComposeFile != tt.want.ComposeFile || got.Commit != tt.want.Commit {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if got.FileSHA256 == "" {
				t.Error("file_sha256 missing")
			}
			if !deploysProxy(narrowed.ComposeManager.Actions[1]) {
				t.Errorf("selected action deploys no proxy service: %v", got.Services)
			}
			if n := len(narrowed.ComposeManager.Actions); n != 2 {
				t.Errorf("narrowed log has %d actions, want 2", n)
			}
		})
	}
}

func TestNarrowDoesNotMutateInput(t *testing.T) {
	replica := loadReplicas(t)[0]
	d := deployment(replica)
	before := len(d.ComposeManager.Actions)
	if _, _, err := Narrow(d); err != nil {
		t.Fatal(err)
	}
	if len(d.ComposeManager.Actions) != before {
		t.Error("Narrow modified the caller's action log")
	}
}

func TestNarrowFailsClosed(t *testing.T) {
	started := nearai.ComposeManagerAction{"action": "compose_manager_started", "image": "nearaidev/compose-manager@sha256:00"}
	certbot := nearai.ComposeManagerAction{"action": "compose_up", "file": "prod/util-renew-certificate.yaml", "services": []string{"certbot-renew"}}
	proxy := nearai.ComposeManagerAction{"action": "compose_up", "file": "prod/x.yaml", "services": []string{"proxy-x"}}
	downProxy := nearai.ComposeManagerAction{"action": "compose_down", "file": "prod/x.yaml", "services": []string{"proxy-x"}}
	downAll := nearai.ComposeManagerAction{"action": "compose_down", "file": "prod/x.yaml"}
	fullUp := nearai.ComposeManagerAction{"action": "compose_up", "file": "prod/x.yaml"}
	tests := []struct {
		name string
		d    nearai.MeasuredDeployment
		want error
	}{
		{"no compose manager", nearai.MeasuredDeployment{}, ErrNoComposeManager},
		{"no proxy deployment", deployment([]nearai.ComposeManagerAction{started, certbot}), ErrNoProxyDeployment},
		{"no manager start", deployment([]nearai.ComposeManagerAction{proxy}), ErrNoManagerStart},
		{"proxy before manager start", deployment([]nearai.ComposeManagerAction{proxy, started, certbot}), ErrNoProxyDeployment},
		{"proxy brought down by service", deployment([]nearai.ComposeManagerAction{started, proxy, downProxy}), ErrNoProxyDeployment},
		{"proxy brought down with file", deployment([]nearai.ComposeManagerAction{started, proxy, downAll}), ErrNoProxyDeployment},
		{"proxy superseded by full-file compose_up", deployment([]nearai.ComposeManagerAction{started, proxy, fullUp}), ErrNoProxyDeployment},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := Narrow(tt.d); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestNarrowIgnoresUnrelatedDownAndSelectsRedeploy(t *testing.T) {
	started := nearai.ComposeManagerAction{"action": "compose_manager_started", "image": "nearaidev/compose-manager@sha256:00"}
	oldProxy := nearai.ComposeManagerAction{"action": "compose_up", "file": "prod/x.yaml", "commit": "old", "services": []string{"proxy-x"}}
	downOld := nearai.ComposeManagerAction{"action": "compose_down", "file": "prod/x.yaml", "services": []string{"proxy-x"}}
	newProxy := nearai.ComposeManagerAction{"action": "compose_up", "file": "prod/x.yaml", "commit": "new", "services": []string{"proxy-x"}}
	downOther := nearai.ComposeManagerAction{"action": "compose_down", "file": "prod/other.yaml"}
	downNonProxy := nearai.ComposeManagerAction{"action": "compose_down", "file": "prod/x.yaml", "services": []string{"nginx"}}

	_, got, err := Narrow(deployment([]nearai.ComposeManagerAction{started, oldProxy, downOld, newProxy, downOther, downNonProxy}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Commit != "new" {
		t.Errorf("commit = %q, want new", got.Commit)
	}
}
