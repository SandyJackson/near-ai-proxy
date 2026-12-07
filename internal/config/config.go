// Package config parses near-ai-proxy's flags and environment.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Config struct {
	Listen          string
	Models          []string
	Provenance      string // enforce | log
	Receipts        string // log | off
	CacheDir        string // empty disables the on-disk provenance cache
	LogFormat       string // text | json
	APIKey          string
	GitHubToken     string
	AttestationTTL  time.Duration
	ProvenanceTTL   time.Duration
	ShutdownTimeout time.Duration
}

// Parse reads flags for cmd ("serve" or "verify") from args, with defaults
// taken from the environment. serve requires an API key; verify does not.
func Parse(cmd string, args []string, getenv func(string) string, output io.Writer) (Config, error) {
	env := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}
	cacheDir := ""
	if dir, err := os.UserCacheDir(); err == nil {
		cacheDir = filepath.Join(dir, "near-ai-proxy")
	}

	var c Config
	var models, keyFile string
	fs := flag.NewFlagSet("near-ai-proxy "+cmd, flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&c.Listen, "listen", env("NEAR_PROXY_LISTEN", "127.0.0.1:3302"), "address to listen on [NEAR_PROXY_LISTEN]")
	fs.StringVar(&models, "models", env("NEAR_PROXY_MODELS", "z-ai/glm-5.3-flash"), "comma-separated allowlist of NEAR TEE models [NEAR_PROXY_MODELS]")
	fs.StringVar(&c.Provenance, "provenance", env("NEAR_PROXY_PROVENANCE", "enforce"), "image provenance check: enforce or log [NEAR_PROXY_PROVENANCE]")
	fs.StringVar(&c.Receipts, "receipts", env("NEAR_PROXY_RECEIPTS", "log"), "verify signed response receipts: log or off [NEAR_PROXY_RECEIPTS]")
	fs.StringVar(&c.CacheDir, "cache-dir", env("NEAR_PROXY_CACHE_DIR", cacheDir), `provenance cache directory; pass -cache-dir "" to disable [NEAR_PROXY_CACHE_DIR]`)
	fs.StringVar(&c.LogFormat, "log-format", env("NEAR_PROXY_LOG_FORMAT", "text"), "log format: text or json [NEAR_PROXY_LOG_FORMAT]")
	fs.StringVar(&keyFile, "api-key-file", env("NEARAI_API_KEY_FILE", ""), "file containing the NEAR AI API key; NEARAI_API_KEY takes precedence [NEARAI_API_KEY_FILE]")
	fs.DurationVar(&c.AttestationTTL, "attestation-ttl", time.Hour, "how long a verification is trusted; refreshed at 80%")
	fs.DurationVar(&c.ProvenanceTTL, "provenance-ttl", 7*24*time.Hour, "how long a cached provenance result is reused")
	fs.DurationVar(&c.ShutdownTimeout, "shutdown-timeout", 30*time.Second, "how long to let in-flight requests finish on shutdown")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if fs.NArg() > 0 {
		return c, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}

	for m := range strings.SplitSeq(models, ",") {
		if m = strings.TrimSpace(m); m != "" {
			c.Models = append(c.Models, m)
		}
	}
	if len(c.Models) == 0 {
		return c, errors.New("at least one model is required")
	}
	if err := oneOf("provenance", c.Provenance, "enforce", "log"); err != nil {
		return c, err
	}
	if err := oneOf("receipts", c.Receipts, "log", "off"); err != nil {
		return c, err
	}
	if err := oneOf("log-format", c.LogFormat, "text", "json"); err != nil {
		return c, err
	}
	if c.AttestationTTL < time.Minute {
		return c, errors.New("attestation-ttl must be at least 1m")
	}

	c.GitHubToken = getenv("GITHUB_TOKEN")
	c.APIKey = strings.TrimSpace(getenv("NEARAI_API_KEY"))
	if c.APIKey == "" && keyFile != "" {
		b, err := os.ReadFile(keyFile)
		if err != nil {
			return c, fmt.Errorf("read API key file: %w", err)
		}
		c.APIKey = strings.TrimSpace(string(b))
	}
	if cmd == "serve" && c.APIKey == "" {
		return c, errors.New("set NEARAI_API_KEY or NEARAI_API_KEY_FILE")
	}
	return c, nil
}

func oneOf(name, v string, allowed ...string) error {
	for _, a := range allowed {
		if v == a {
			return nil
		}
	}
	return fmt.Errorf("%s must be one of %s, got %q", name, strings.Join(allowed, ", "), v)
}
