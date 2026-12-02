// Command controlplane serves the action catalog to GitHub Actions runners.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/cloudyhomelab/control-plane/internal/api"
	"github.com/cloudyhomelab/control-plane/internal/auth"
	"github.com/cloudyhomelab/control-plane/internal/config"
	"github.com/cloudyhomelab/control-plane/internal/github"
	"github.com/cloudyhomelab/control-plane/internal/jobs"
	"github.com/cloudyhomelab/control-plane/internal/source"
)

// Set by release builds with -ldflags "-X main.version=X.Y.Z".
var version = "dev"

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfgDir := flag.String("config", "/etc/controlplane", "config directory")
	listen := flag.String("listen", "127.0.0.1:8080", "listen address")
	dataDir := flag.String("data-dir", "/var/lib/controlplane", "state directory")
	devAuth := flag.Bool("insecure-dev-auth", false, "accept unsigned base64 JSON claims as tokens (loopback only)")
	check := flag.Bool("check", false, "validate the config directory and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return nil
	}

	cfg, err := config.Load(*cfgDir)
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if *check {
		printCheck(*cfgDir, cfg)
		return nil
	}

	owners := cfg.Server.OwnerLogins()
	var verifier auth.Verifier
	if *devAuth {
		if !isLoopback(*listen) {
			return errors.New("-insecure-dev-auth requires a loopback listen address")
		}
		slog.Warn("INSECURE dev auth enabled: tokens are not verified")
		verifier = auth.Dev{Owners: owners}
	} else {
		verifier = auth.NewOIDC(context.Background(), cfg.Server.OIDCIssuer, cfg.Server.OIDCJWKSURL,
			cfg.Server.OIDCAudience, owners)
	}

	if err := os.MkdirAll(*dataDir, 0o750); err != nil {
		return err
	}
	store, err := jobs.OpenStore(filepath.Join(*dataDir, "controlplane.db"))
	if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	defer store.Close()
	if count, err := store.FailInterrupted(context.Background()); err != nil {
		return err
	} else if count > 0 {
		slog.Warn("marked interrupted jobs as failed", "count", count)
	}

	tokens := map[string]string{}
	for login, owner := range cfg.Server.Owners {
		if owner.GitHubTokenEnv == "" {
			continue
		}
		tokens[login] = os.Getenv(owner.GitHubTokenEnv)
		if tokens[login] == "" {
			slog.Warn("GitHub token variable is empty; approvals are read without a token", "owner", login, "variable", owner.GitHubTokenEnv)
		}
	}
	src := source.New(cfg.Repos)
	mgr := jobs.NewManager(cfg, store, src, *dataDir)
	if err := mgr.RemoveCheckouts(); err != nil {
		return fmt.Errorf("remove leftover checkouts: %w", err)
	}
	// Releases up to 0.4.0 kept a mirror of each repo here; nothing reads it any more.
	if err := os.RemoveAll(filepath.Join(*dataDir, "repos")); err != nil {
		return fmt.Errorf("remove repo mirrors: %w", err)
	}
	srv := &http.Server{
		Addr: *listen,
		Handler: api.New(cfg, store, mgr, src, verifier, github.Client{
			APIURL: cfg.Server.GitHubAPIURL,
			Tokens: tokens,
		}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Submit may fetch from git, so allow a generous write timeout.
		WriteTimeout: 3 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", *listen, "actions", len(cfg.Actions))
		errc <- srv.ListenAndServe()
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	slog.Info("shutting down; cancelling active jobs")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	mgr.Shutdown()
	return nil
}

func printCheck(dir string, cfg *config.Config) {
	counts := map[string]int{}
	for _, action := range cfg.Actions {
		counts[action.File]++
	}
	for _, file := range cfg.Files {
		path := filepath.Join(dir, file)
		switch file {
		case config.ServerFile, config.EnvProfilesFile:
			fmt.Printf("%s: OK\n", path)
		default:
			fmt.Printf("%s: OK, actions: %d\n", path, counts[file])
		}
	}
	fmt.Printf("%s: OK, actions: %d\n", dir, len(cfg.Actions))
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	address := net.ParseIP(host)
	return address != nil && address.IsLoopback()
}
