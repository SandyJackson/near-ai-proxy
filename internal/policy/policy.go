// Package policy decides which part of a model node's Compose Manager action
// log the image provenance check applies to.
//
// NEAR model nodes run a measured Compose Manager that deploys services
// afterwards and records each deployment in a signed action log. The SDK's
// provenance check inspects only the latest compose_up action. On live nodes
// that is often an unrelated utility (a certbot renewal, an nginx restart), so
// the check fails for the wrong reason. Narrow picks the action that deployed
// the inference proxy, which holds the E2EE key, instead.
package policy

import (
	"errors"
	"slices"
	"strings"

	nearai "github.com/nearai/inference-sdk/go"
)

// ProxyServicePrefix is NEAR's naming convention for inference-proxy services
// (for example "proxy-glm53"). It is a heuristic: NEAR does not document it.
const ProxyServicePrefix = "proxy-"

var (
	ErrNoComposeManager  = errors.New("deployment has no Compose Manager attestation")
	ErrNoManagerStart    = errors.New("compose manager log has no compose_manager_started action")
	ErrNoProxyDeployment = errors.New("compose manager log has no inference-proxy deployment")
)

// Deployment identifies the deployment action that provenance is checked
// against. Every field comes from the attested action log and is immutable for
// a given action, so it also serves as a cache key.
type Deployment struct {
	ManagerImage string   `json:"compose_manager_image"`
	ComposeFile  string   `json:"compose_file"`
	Commit       string   `json:"compose_commit"`
	FileSHA256   string   `json:"compose_file_sha256"`
	Services     []string `json:"services"`
}

// Narrow returns a copy of d whose action log holds only the latest
// compose_manager_started action and the latest active compose_up in that
// manager epoch that deployed an inference-proxy service, plus a description
// of that deployment. It fails closed when either action is missing or when
// every proxy deployment in the current epoch was later brought down.
func Narrow(d nearai.MeasuredDeployment) (nearai.MeasuredDeployment, Deployment, error) {
	if d.ComposeManager == nil {
		return d, Deployment{}, ErrNoComposeManager
	}
	var started, deployed nearai.ComposeManagerAction
	downAll := map[string]bool{}
	downSvc := map[string]map[string]bool{}
	for _, a := range slices.Backward(d.ComposeManager.Actions) {
		switch a["action"] {
		case "compose_manager_started":
			started = a
			goto done
		case "compose_down":
			if deployed != nil {
				continue
			}
			file := str(a, "file")
			svcs := services(a)
			if len(svcs) == 0 {
				downAll[file] = true
			} else {
				if downSvc[file] == nil {
					downSvc[file] = map[string]bool{}
				}
				for _, s := range svcs {
					downSvc[file][s] = true
				}
			}
		case "compose_up":
			if deployed != nil {
				continue
			}
			file := str(a, "file")
			if downAll[file] {
				continue
			}
			if len(services(a)) == 0 {
				// Full-file compose_up replaces every service in file; fail closed
				// rather than falling back to an earlier deployment of the same file.
				downAll[file] = true
				continue
			}
			if deploysActiveProxy(a, downSvc[file]) {
				deployed = a
			}
		}
	}
done:
	if started == nil {
		return d, Deployment{}, ErrNoManagerStart
	}
	if deployed == nil {
		return d, Deployment{}, ErrNoProxyDeployment
	}
	cm := *d.ComposeManager
	cm.Actions = []nearai.ComposeManagerAction{started, deployed}
	d.ComposeManager = &cm
	return d, Deployment{
		ManagerImage: str(started, "image"),
		ComposeFile:  str(deployed, "file"),
		Commit:       str(deployed, "commit"),
		FileSHA256:   str(deployed, "file_sha256"),
		Services:     services(deployed),
	}, nil
}

func deploysProxy(a nearai.ComposeManagerAction) bool {
	return deploysActiveProxy(a, nil)
}

func deploysActiveProxy(a nearai.ComposeManagerAction, down map[string]bool) bool {
	return slices.ContainsFunc(services(a), func(s string) bool {
		return strings.HasPrefix(s, ProxyServicePrefix) && !down[s]
	})
}

func services(a nearai.ComposeManagerAction) []string {
	s, _ := a["services"].([]string)
	return s
}

func str(a nearai.ComposeManagerAction, key string) string {
	s, _ := a[key].(string)
	return s
}
