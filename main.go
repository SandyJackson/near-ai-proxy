// Command near-ai-proxy is a local OpenAI-compatible proxy to NEAR AI Cloud
// that verifies the gateway and model TEE attestations and end-to-end
// encrypts every request to the attested model key.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/SandyJackson/near-ai-proxy/internal/config"
	"github.com/SandyJackson/near-ai-proxy/internal/provenance"
	"github.com/SandyJackson/near-ai-proxy/internal/server"
	"github.com/SandyJackson/near-ai-proxy/internal/trust"
)

// version is set with -ldflags "-X main.version=...".
var version = ""

const usage = `Usage:
  near-ai-proxy [serve] [flags]   run the proxy (default)
  near-ai-proxy verify [flags]    verify the allowlisted models, print the result and exit
  near-ai-proxy version           print the version

Run "near-ai-proxy serve -h" or "near-ai-proxy verify -h" for flags.
`

func main() {
	cmd, args := "serve", os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "serve", "verify":
			cmd, args = args[0], args[1:]
		case "version", "-version", "--version":
			fmt.Println(versionString())
			return
		case "help", "-h", "-help", "--help":
			fmt.Print(usage)
			return
		}
	}
	cfg, err := config.Parse(cmd, args, os.Getenv, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "near-ai-proxy:", err)
		os.Exit(2)
	}
	log := newLogger(cfg.LogFormat)
	slog.SetDefault(log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cmd == "verify" {
		err = runVerify(ctx, cfg, log)
	} else {
		err = runServe(ctx, cfg, log)
	}
	if err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func newTrust(cfg config.Config, log *slog.Logger) (*trust.Trust, error) {
	return trust.New(trust.Options{
		APIKey:          cfg.APIKey,
		Models:          cfg.Models,
		Provenance:      cfg.Provenance,
		Checker:         provenance.NewChecker(provenance.SDKVerifier(cfg.GitHubToken), cfg.CacheDir, cfg.ProvenanceTTL),
		TTL:             cfg.AttestationTTL,
		DisableReceipts: cfg.Receipts != "log",
		Logger:          log,
	})
}

func runVerify(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	t, err := newTrust(cfg, log)
	if err != nil {
		return err
	}
	defer t.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	var failed error
	for _, m := range cfg.Models {
		if _, err := t.Verify(ctx, m); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", m, err))
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]any{"models": t.Document()}); err != nil {
		return err
	}
	return failed
}

func runServe(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	t, err := newTrust(cfg, log)
	if err != nil {
		return err
	}
	defer t.Close()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	handler := server.New(t, server.Options{
		Listen:   ln.Addr().String(),
		Models:   cfg.Models,
		Receipts: cfg.Receipts == "log",
		Logger:   log,
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}

	verifyCtx, stopVerify := context.WithCancel(ctx)
	defer stopVerify()
	go t.Run(verifyCtx)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	log.Info("listening", "base_url", "http://"+ln.Addr().String()+"/v1", "models", cfg.Models,
		"provenance", cfg.Provenance, "version", versionString())

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down", "timeout", cfg.ShutdownTimeout)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	handler.WaitReceipts(shutdownCtx)
	return err
}

func newLogger(format string) *slog.Logger {
	if format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, nil))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, nil))
}

func versionString() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return "dev-" + s.Value[:12]
			}
		}
		return info.Main.Version
	}
	return "dev"
}
