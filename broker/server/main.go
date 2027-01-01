package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	logger := log.New(os.Stderr, "[rayneo-broker] ", log.LstdFlags|log.LUTC)

	defaultListen := envOrDefault("BROKER_LISTEN", ":8787")
	defaultState := defaultStatePath()
	defaultRequireHTTPS := strings.EqualFold(strings.TrimSpace(os.Getenv("BROKER_REQUIRE_HTTPS")), "true") ||
		strings.TrimSpace(os.Getenv("BROKER_REQUIRE_HTTPS")) == "1"

	defaultProxyListen := envOrDefault("PROXY_LISTEN", "")
	defaultProxyAuth := envOrDefault("PROXY_AUTH", "")
	defaultProxyTLSCert := envOrDefault("PROXY_TLS_CERT", "")
	defaultProxyTLSKey := envOrDefault("PROXY_TLS_KEY", "")
	defaultProxyCADir := envOrDefault("PROXY_CA_DIR", "")
	defaultProxyFPFile := envOrDefault("PROXY_FP_FILE", "")
	defaultProxyMITMMode := envOrDefault("PROXY_MITM_MODE", proxyMITMModeOnDemand)
	defaultProxyCaptureWin := parseEnvDuration("PROXY_CAPTURE_WINDOW", defaultCaptureWindow)

	listenAddr := flag.String("listen", defaultListen, "HTTP listen address (env: BROKER_LISTEN)")
	stateFile := flag.String("state", defaultState, "Path to persistent JSON state file with 0600 perms (env: BROKER_STATE_FILE)")
	requireHTTPS := flag.Bool("require-https", defaultRequireHTTPS, "Reject non-HTTPS requests without X-Forwarded-Proto: https (env: BROKER_REQUIRE_HTTPS)")

	proxyListen := flag.String("proxy-listen", defaultProxyListen, "Optional Selective-MITM CONNECT proxy listen address, e.g. :8443 or 127.0.0.1:8888 (env: PROXY_LISTEN)")
	proxyAuth := flag.String("proxy-auth", defaultProxyAuth, "Proxy Basic auth credentials in username:password format, >=16 char password (env: PROXY_AUTH)")
	proxyTLSCert := flag.String("proxy-tls-cert", defaultProxyTLSCert, "Optional outer TLS cert PEM for HTTPS proxy listener (env: PROXY_TLS_CERT)")
	proxyTLSKey := flag.String("proxy-tls-key", defaultProxyTLSKey, "Optional outer TLS key PEM for HTTPS proxy listener (env: PROXY_TLS_KEY)")
	proxyCADir := flag.String("proxy-ca-dir", defaultProxyCADir, "Directory for Selective-MITM Root CA & iOS .mobileconfig (default: <state-dir>/ca; env: PROXY_CA_DIR)")
	proxyFPFile := flag.String("proxy-fp-file", defaultProxyFPFile, "Path to persisted learned passthrough fingerprints JSON (default: <state-dir>/passthrough-fingerprints.json; env: PROXY_FP_FILE)")
	proxyMITMMode := flag.String("proxy-mitm-mode", defaultProxyMITMMode, "Selective-MITM mode: on-demand (default, full passthrough while token fresh) or selective (env: PROXY_MITM_MODE)")
	proxyCaptureWindow := flag.Duration("proxy-capture-window", defaultProxyCaptureWin, "Lead window before token expiry to re-enable Flutter MITM in on-demand mode (env: PROXY_CAPTURE_WINDOW)")
	proxyInitCA := flag.Bool("proxy-init-ca", false, "Generate (or verify existing) Selective-MITM Root CA + iOS .mobileconfig and exit")
	flag.Parse()

	resolvedState := expandHome(strings.TrimSpace(*stateFile))
	stateDir := filepath.Dir(resolvedState)

	resolvedCADir := expandHome(strings.TrimSpace(*proxyCADir))
	if resolvedCADir == "" {
		resolvedCADir = filepath.Join(stateDir, "ca")
	}
	resolvedFPFile := expandHome(strings.TrimSpace(*proxyFPFile))
	if resolvedFPFile == "" {
		resolvedFPFile = filepath.Join(stateDir, "passthrough-fingerprints.json")
	}

	if *proxyInitCA {
		ca, created, err := LoadOrCreateCA(resolvedCADir)
		if err != nil {
			logger.Fatalf("failed to initialize Selective-MITM CA: %v", err)
		}
		action := "verified existing"
		if created {
			action = "generated new"
		}
		fmt.Printf("%s Selective-MITM Root CA in %s:\n", action, ca.caDir)
		fmt.Printf("  CA cert (PEM)       : %s\n", ca.certPath)
		fmt.Printf("  CA key  (PEM, 0600) : %s\n", ca.keyPath)
		fmt.Printf("  iOS profile         : %s\n", ca.profilePath)
		fmt.Printf("Install %s on iPhone, then enable full trust in:\n", filepath.Base(ca.profilePath))
		fmt.Printf("  Settings -> General -> About -> Certificate Trust Settings\n")
		return
	}

	secrets := SecretSet{
		Shared: os.Getenv("BROKER_SECRET"),
		Read:   os.Getenv("BROKER_READ_SECRET"),
		Write:  os.Getenv("BROKER_WRITE_SECRET"),
	}
	if ok, reason := secrets.Validate(); !ok {
		if reason == "weak_or_placeholder_secret" {
			logger.Fatal("configured broker secret is too weak or a placeholder (minimum 32 random chars, e.g. `openssl rand -hex 32`)")
		}
		logger.Fatal("BROKER_SECRET (or BROKER_READ_SECRET / BROKER_WRITE_SECRET) environment variable is required (refusing to start without authentication)")
	}

	store, err := NewStore(resolvedState)
	if err != nil {
		logger.Fatalf("failed to initialize state store (%s): %v", resolvedState, err)
	}

	broker := NewBrokerWithSecrets(store, secrets, logger)
	broker.requireHTTPS = *requireHTTPS

	var proxy *SelectiveProxy
	var proxyLn net.Listener
	if strings.TrimSpace(*proxyListen) != "" {
		ca, created, err := LoadOrCreateCA(resolvedCADir)
		if err != nil {
			logger.Fatalf("failed to initialize Selective-MITM CA (%s): %v", resolvedCADir, err)
		}
		if created {
			logger.Printf("generated new Selective-MITM Root CA: cert=%s profile=%s", ca.certPath, ca.profilePath)
		} else {
			logger.Printf("loaded Selective-MITM Root CA: cert=%s profile=%s", ca.certPath, ca.profilePath)
		}

		registry, err := NewFingerprintRegistry(resolvedFPFile)
		if err != nil {
			logger.Fatalf("failed to initialize fingerprint registry (%s): %v", resolvedFPFile, err)
		}

		proxyCfg := ProxyConfig{
			ListenAddr:      strings.TrimSpace(*proxyListen),
			Auth:            *proxyAuth,
			TLSCertFile:     strings.TrimSpace(*proxyTLSCert),
			TLSKeyFile:      strings.TrimSpace(*proxyTLSKey),
			CADir:           resolvedCADir,
			FingerprintFile: resolvedFPFile,
			MITMMode:        strings.TrimSpace(*proxyMITMMode),
			CaptureWindow:   *proxyCaptureWindow,
		}
		proxy, err = NewSelectiveProxy(proxyCfg, store, ca, registry, logger)
		if err != nil {
			logger.Fatalf("invalid selective proxy configuration: %v", err)
		}
		proxyLn, err = proxy.Listen()
		if err != nil {
			logger.Fatalf("failed to listen selective proxy on %s: %v", proxyCfg.ListenAddr, err)
		}
		if proxyCfg.TLSCertFile == "" && !isLoopbackListenAddr(proxyCfg.ListenAddr) {
			logger.Printf("WARNING: selective proxy listening on non-loopback %s without outer TLS (-proxy-tls-cert/-proxy-tls-key); terminate TLS via Nginx/Caddy stream or WireGuard", proxyCfg.ListenAddr)
		}
		broker.proxy = proxy
	}

	srv := &http.Server{
		Addr:              strings.TrimSpace(*listenAddr),
		Handler:           broker,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() {
		logger.Printf("broker listening on %s (state=%s)", srv.Addr, resolvedState)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("broker http server: %w", err)
		}
	}()

	if proxy != nil && proxyLn != nil {
		go func() {
			scheme := "http"
			if strings.TrimSpace(*proxyTLSCert) != "" {
				scheme = "https"
			}
			logger.Printf("selective proxy listening on %s (%s CONNECT, mode=%s, capture_window=%s, allowlist=xr-api-*.rayneo.{cn,com}:443)",
				proxyLn.Addr().String(), scheme, proxy.cfg.MITMMode, proxy.cfg.CaptureWindow)
			if err := proxy.Serve(proxyLn); err != nil {
				errCh <- fmt.Errorf("selective proxy: %w", err)
			}
		}()
	}

	select {
	case err := <-errCh:
		logger.Fatalf("server error: %v", err)
	case <-ctx.Done():
		logger.Printf("shutdown signal received, draining connections...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("broker graceful shutdown failed: %v", err)
		}
		if proxy != nil {
			if err := proxy.Shutdown(shutdownCtx); err != nil {
				logger.Printf("selective proxy graceful shutdown failed: %v", err)
			}
		}
		logger.Printf("shutdown complete")
	}
}

func isLoopbackListenAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseEnvDuration(key string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return fallback
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func defaultStatePath() string {
	if v := strings.TrimSpace(os.Getenv("BROKER_STATE_FILE")); v != "" {
		return v
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "rayneo-broker", "state.json")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "rayneo-broker", "state.json")
	}
	return "./broker-state.json"
}

func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	return filepath.Join(home, p[2:])
}
