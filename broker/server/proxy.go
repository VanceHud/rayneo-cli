package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	proxyMITMModeOnDemand  = "on-demand"
	proxyMITMModeSelective = "selective"

	defaultCaptureWindow    = 15 * time.Minute
	defaultArmDuration      = 10 * time.Minute
	maxArmDuration          = 60 * time.Minute
	minProxyPasswordLen     = 16
	maxConcurrentTunnels    = 256
	proxyHeaderReadTimeout  = 15 * time.Second
	clientHelloReadTimeout  = 10 * time.Second
	mitmHandshakeTimeout    = 10 * time.Second
	upstreamDialTimeout     = 15 * time.Second
	firstRequestReadTimeout = 15 * time.Second
	keepAliveReadTimeout    = 60 * time.Second
	maxAuthResponseCapture  = 2 * 1024 * 1024
	maxAuthGzipDecompressed = 4 * 1024 * 1024
)

var accountIDHeaderNames = []string{
	"account-id",
	"accountid",
	"account_id",
	"xr-account-id",
}

// ProxyConfig configures the embedded Selective-MITM HTTPS/HTTP CONNECT proxy.
type ProxyConfig struct {
	ListenAddr           string
	Auth                 string // "username:password" (required when ListenAddr != "")
	TLSCertFile          string
	TLSKeyFile           string
	CADir                string
	FingerprintFile      string
	MITMMode             string        // "on-demand" (default) or "selective"
	CaptureWindow        time.Duration // lead time before expires_at to re-enable Flutter MITM in on-demand mode
	AllowPrivateUpstream bool          // test-only override to allow dialing loopback/private mock upstreams
}

// ProxyStats holds lock-free operational counters (never contains secrets/tokens).
type ProxyStats struct {
	TotalConnects        int64 `json:"total_connects"`
	RejectedAuth         int64 `json:"rejected_auth"`
	RejectedTarget       int64 `json:"rejected_target"`
	PassthroughHeuristic int64 `json:"passthrough_heuristic"`
	PassthroughLearned   int64 `json:"passthrough_learned"`
	PassthroughOnDemand  int64 `json:"passthrough_on_demand"`
	PassthroughOther     int64 `json:"passthrough_other"`
	MITMSessions         int64 `json:"mitm_sessions"`
	AutoLearnedCount     int64 `json:"auto_learned_count"`
	TokensCaptured       int64 `json:"tokens_captured"`
}

// ProxyStatusSnapshot is returned by GET /v1/proxy/status.
type ProxyStatusSnapshot struct {
	Enabled                 bool               `json:"enabled"`
	Mode                    string             `json:"mode"`
	CaptureWindowSeconds    int64              `json:"capture_window_seconds"`
	CaptureActive           bool               `json:"capture_active"`
	CaptureReason           string             `json:"capture_reason"`
	ArmedUntil              string             `json:"armed_until,omitempty"`
	PassthroughFingerprints []PassthroughEntry `json:"passthrough_fingerprints"`
	VerifiedFingerprints    int                `json:"verified_fingerprints"`
	Stats                   ProxyStats         `json:"stats"`
}

// SelectiveProxy is an authenticated HTTPS/HTTP CONNECT proxy restricted solely to
// RayNeo API hosts (`xr-api-*.rayneo.{cn,com}:443`). It inspects the initial TLS
// ClientHello before deciding whether to splice raw TCP passthrough (for pinned
// native C++ AIRuntime / OpenSSL 3.x and fresh-token windows) or selectively MITM
// Flutter REST traffic to passively mirror access tokens into the local Broker store.
type SelectiveProxy struct {
	cfg      ProxyConfig
	authHash [32]byte
	store    *Store
	ca       *CertAuthority
	registry *FingerprintRegistry
	logger   *log.Logger
	now      func() time.Time

	dialUpstreamTCP func(ctx context.Context, host, port string) (net.Conn, error)
	upstreamTLSCfg  func(host string) *tls.Config

	sem chan struct{}

	armMu    sync.RWMutex
	armUntil time.Time

	totalConnects        atomic.Int64
	rejectedAuth         atomic.Int64
	rejectedTarget       atomic.Int64
	passthroughHeuristic atomic.Int64
	passthroughLearned   atomic.Int64
	passthroughOnDemand  atomic.Int64
	passthroughOther     atomic.Int64
	mitmSessions         atomic.Int64
	autoLearnedCount     atomic.Int64
	tokensCaptured       atomic.Int64

	lnMu        sync.Mutex
	listener    net.Listener
	connsMu     sync.Mutex
	activeConns map[net.Conn]struct{}
	wg          sync.WaitGroup
}

// ValidateProxyAuth validates that rawAuth is "username:password" with a strong
// non-placeholder password.
func ValidateProxyAuth(rawAuth string) ([32]byte, error) {
	var zero [32]byte
	rawAuth = strings.TrimSpace(rawAuth)
	idx := strings.IndexByte(rawAuth, ':')
	if idx <= 0 || idx == len(rawAuth)-1 {
		return zero, errors.New("PROXY_AUTH must be in username:password format")
	}
	user := rawAuth[:idx]
	pass := rawAuth[idx+1:]
	if hasControlChars(user) || hasControlChars(pass) {
		return zero, errors.New("PROXY_AUTH must not contain control characters")
	}
	if len(pass) < minProxyPasswordLen {
		return zero, fmt.Errorf("PROXY_AUTH password must be at least %d characters", minProxyPasswordLen)
	}
	lower := strings.ToLower(pass)
	if forbiddenSecrets[lower] || strings.Contains(lower, "replace-with") {
		return zero, errors.New("PROXY_AUTH password must not be a placeholder")
	}
	distinct := make(map[rune]struct{}, 4)
	for _, r := range pass {
		distinct[r] = struct{}{}
	}
	if len(distinct) < 4 {
		return zero, errors.New("PROXY_AUTH password has insufficient character diversity")
	}
	return sha256.Sum256([]byte(rawAuth)), nil
}

// NewSelectiveProxy validates config and initializes the SelectiveProxy.
func NewSelectiveProxy(cfg ProxyConfig, store *Store, ca *CertAuthority, registry *FingerprintRegistry, logger *log.Logger) (*SelectiveProxy, error) {
	if store == nil {
		return nil, errors.New("store is required")
	}
	if ca == nil {
		return nil, errors.New("certificate authority is required")
	}
	if registry == nil {
		return nil, errors.New("fingerprint registry is required")
	}
	authHash, err := ValidateProxyAuth(cfg.Auth)
	if err != nil {
		return nil, err
	}
	if (strings.TrimSpace(cfg.TLSCertFile) == "") != (strings.TrimSpace(cfg.TLSKeyFile) == "") {
		return nil, errors.New("both -proxy-tls-cert and -proxy-tls-key must be set together")
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.MITMMode))
	if mode == "" {
		mode = proxyMITMModeOnDemand
	}
	if mode != proxyMITMModeOnDemand && mode != proxyMITMModeSelective {
		return nil, fmt.Errorf("invalid -proxy-mitm-mode %q (expected %q or %q)", mode, proxyMITMModeOnDemand, proxyMITMModeSelective)
	}
	cfg.MITMMode = mode
	if cfg.CaptureWindow <= 0 {
		cfg.CaptureWindow = defaultCaptureWindow
	}
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}

	p := &SelectiveProxy{
		cfg:         cfg,
		authHash:    authHash,
		store:       store,
		ca:          ca,
		registry:    registry,
		logger:      logger,
		now:         time.Now,
		sem:         make(chan struct{}, maxConcurrentTunnels),
		activeConns: make(map[net.Conn]struct{}),
	}
	p.dialUpstreamTCP = p.defaultDialUpstreamTCP
	p.upstreamTLSCfg = func(host string) *tls.Config {
		return &tls.Config{
			ServerName: host,
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		}
	}
	return p, nil
}

// Listen creates the proxy listener (TLS when TLSCertFile/TLSKeyFile are configured,
// plain TCP otherwise).
func (p *SelectiveProxy) Listen() (net.Listener, error) {
	tcpLn, err := net.Listen("tcp", strings.TrimSpace(p.cfg.ListenAddr))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.cfg.TLSCertFile) != "" {
		reloader, err := newReloadableTLSConfig(p.cfg.TLSCertFile, p.cfg.TLSKeyFile)
		if err != nil {
			_ = tcpLn.Close()
			return nil, err
		}
		tlsCfg := &tls.Config{
			GetCertificate: reloader.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
		}
		return tls.NewListener(tcpLn, tlsCfg), nil
	}
	return tcpLn, nil
}

// Serve accepts incoming proxy connections until ln is closed.
func (p *SelectiveProxy) Serve(ln net.Listener) error {
	p.lnMu.Lock()
	p.listener = ln
	p.lnMu.Unlock()

	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		select {
		case p.sem <- struct{}{}:
		default:
			p.logger.Printf("proxy: rejecting connection (concurrency limit %d reached)", maxConcurrentTunnels)
			_ = conn.Close()
			continue
		}
		p.trackConn(conn, true)
		p.wg.Add(1)
		go func(c net.Conn) {
			defer p.wg.Done()
			defer p.trackConn(c, false)
			defer func() { <-p.sem }()
			defer c.Close()
			p.handleClientConn(c)
		}(conn)
	}
}

func (p *SelectiveProxy) trackConn(c net.Conn, add bool) {
	p.connsMu.Lock()
	if add {
		p.activeConns[c] = struct{}{}
	} else {
		delete(p.activeConns, c)
	}
	p.connsMu.Unlock()
}

func (p *SelectiveProxy) closeActiveConns() {
	p.connsMu.Lock()
	conns := make([]net.Conn, 0, len(p.activeConns))
	for c := range p.activeConns {
		conns = append(conns, c)
	}
	p.connsMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// Shutdown closes the proxy listener and waits for active tunnels to drain or ctx to expire,
// force-closing any remaining active connections if ctx expires.
func (p *SelectiveProxy) Shutdown(ctx context.Context) error {
	p.lnMu.Lock()
	ln := p.listener
	p.lnMu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		p.closeActiveConns()
		<-done
		return ctx.Err()
	}
}

// ArmCapture temporarily forces selective Flutter MITM in on-demand mode
// (pinned OpenSSL / AIRuntime clients STILL receive raw TCP passthrough).
func (p *SelectiveProxy) ArmCapture(d time.Duration) time.Time {
	if d <= 0 {
		d = defaultArmDuration
	}
	if d > maxArmDuration {
		d = maxArmDuration
	}
	until := p.now().UTC().Add(d).Truncate(time.Second)
	p.armMu.Lock()
	p.armUntil = until
	p.armMu.Unlock()
	p.logger.Printf("proxy: capture window armed until %s (pinned OpenSSL still bypassed)", formatUTCSeconds(until))
	return until
}

// ShouldCapture reports whether non-pinned Flutter connections should currently
// be selectively MITM'd to capture/refresh the token.
func (p *SelectiveProxy) ShouldCapture(now time.Time) (bool, string) {
	if p.cfg.MITMMode == proxyMITMModeSelective {
		return true, "mode_selective"
	}
	p.armMu.RLock()
	armed := now.UTC().Before(p.armUntil)
	p.armMu.RUnlock()
	if armed {
		return true, "manual_capture_armed"
	}
	st, _ := p.store.GetActive(now)
	if st == nil {
		return true, "no_token"
	}
	expired, rem := computeExpiry(st.ExpiresAt, now)
	if expired {
		return true, "token_expired"
	}
	if st.ExpiresEstimated {
		// Wait for one authoritative /authapi/token/refresh or /identify/quickLogin
		// so we know the true server expiry before entering long-window passthrough.
		return true, "awaiting_exact_ttl"
	}
	if time.Duration(rem)*time.Second <= p.cfg.CaptureWindow {
		return true, "within_refresh_window"
	}
	return false, "token_fresh"
}

// Status returns a secret-free diagnostic snapshot of the selective proxy.
func (p *SelectiveProxy) Status() ProxyStatusSnapshot {
	now := p.now().UTC()
	active, reason := p.ShouldCapture(now)
	p.armMu.RLock()
	armUntil := p.armUntil
	p.armMu.RUnlock()
	armedStr := ""
	if now.Before(armUntil) {
		armedStr = formatUTCSeconds(armUntil)
	}
	fps, verifiedCount := p.registry.Snapshot()
	return ProxyStatusSnapshot{
		Enabled:                 true,
		Mode:                    p.cfg.MITMMode,
		CaptureWindowSeconds:    int64(p.cfg.CaptureWindow / time.Second),
		CaptureActive:           active,
		CaptureReason:           reason,
		ArmedUntil:              armedStr,
		PassthroughFingerprints: fps,
		VerifiedFingerprints:    verifiedCount,
		Stats: ProxyStats{
			TotalConnects:        p.totalConnects.Load(),
			RejectedAuth:         p.rejectedAuth.Load(),
			RejectedTarget:       p.rejectedTarget.Load(),
			PassthroughHeuristic: p.passthroughHeuristic.Load(),
			PassthroughLearned:   p.passthroughLearned.Load(),
			PassthroughOnDemand:  p.passthroughOnDemand.Load(),
			PassthroughOther:     p.passthroughOther.Load(),
			MITMSessions:         p.mitmSessions.Load(),
			AutoLearnedCount:     p.autoLearnedCount.Load(),
			TokensCaptured:       p.tokensCaptured.Load(),
		},
	}
}

func (p *SelectiveProxy) authorizeProxyHeader(hdr string) bool {
	hdr = strings.TrimSpace(hdr)
	spaceIdx := strings.IndexByte(hdr, ' ')
	if spaceIdx <= 0 || !strings.EqualFold(hdr[:spaceIdx], "Basic") {
		return false
	}
	encoded := strings.TrimSpace(hdr[spaceIdx+1:])
	if encoded == "" || len(encoded) > 1024 {
		return false
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	h := sha256.Sum256(decoded)
	return subtle.ConstantTimeCompare(h[:], p.authHash[:]) == 1
}

func (p *SelectiveProxy) handleClientConn(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(proxyHeaderReadTimeout))
	br := bufio.NewReaderSize(conn, 8192)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	if !p.authorizeProxyHeader(req.Header.Get("Proxy-Authorization")) {
		p.rejectedAuth.Add(1)
		_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"rayneo-selective-proxy\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}

	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\nAllow: CONNECT\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}

	target := strings.TrimSpace(req.Host)
	if target == "" && req.URL != nil {
		target = strings.TrimSpace(req.URL.Host)
	}
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		p.rejectedTarget.Add(1)
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if port != "443" || !rayNeoAPIHostRe.MatchString(host) {
		p.rejectedTarget.Add(1)
		p.logger.Printf("proxy: rejected CONNECT target=%q (only xr-api-*.rayneo.{cn,com}:443 allowed)", target)
		_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}

	p.totalConnects.Add(1)
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// Preserve any early bytes already buffered by bufio.Reader.
	var tunnelConn net.Conn = conn
	if buffered := br.Buffered(); buffered > 0 {
		early := make([]byte, buffered)
		if _, err := io.ReadFull(br, early); err == nil {
			tunnelConn = &prefixConn{Conn: conn, prefix: early}
		}
	}

	info, rawHello, err := readClientHello(tunnelConn, clientHelloReadTimeout)
	if err != nil || info == nil {
		if len(rawHello) == 0 {
			return
		}
		p.passthroughOther.Add(1)
		p.logger.Printf("proxy: passthrough host=%s reason=client_hello_parse_fallback", host)
		p.handlePassthrough(tunnelConn, rawHello, host, port)
		return
	}

	// Defense-in-depth: reject mismatched SNI smuggling attempts.
	if info.SNI != "" && !strings.EqualFold(info.SNI, host) {
		p.rejectedTarget.Add(1)
		p.logger.Printf("proxy: rejected mismatched SNI=%q for CONNECT host=%q", info.SNI, host)
		return
	}

	// Layer 1: Heuristic detection of pinned OpenSSL 3.x (AIRuntime / libconnect_core.so).
	if pinned, reason := info.LooksPinnedOpenSSL(); pinned {
		p.passthroughHeuristic.Add(1)
		p.logger.Printf("proxy: passthrough host=%s fp=%s ciphers=%d alpn=%v reason=%s",
			host, info.Fingerprint, len(info.CipherSuites), info.ALPN, reason)
		p.handlePassthrough(tunnelConn, rawHello, host, port)
		return
	}

	// Layer 2: Auto-learned pinned fingerprints persisted from prior TLS rejections.
	if entry, learned := p.registry.IsPassthrough(info.Fingerprint); learned {
		p.passthroughLearned.Add(1)
		p.registry.RecordPassthroughHit(info.Fingerprint, p.now())
		p.logger.Printf("proxy: passthrough host=%s fp=%s reason=learned(%s)",
			host, info.Fingerprint, entry.Reason)
		p.handlePassthrough(tunnelConn, rawHello, host, port)
		return
	}

	// Layer 3: Token-TTL on-demand mode — full passthrough whenever token is fresh.
	captureActive, captureReason := p.ShouldCapture(p.now())
	if !captureActive {
		p.passthroughOnDemand.Add(1)
		p.handlePassthrough(tunnelConn, rawHello, host, port)
		return
	}

	p.mitmSessions.Add(1)
	p.logger.Printf("proxy: selective-mitm host=%s fp=%s ciphers=%d alpn=%v reason=%s",
		host, info.Fingerprint, len(info.CipherSuites), info.ALPN, captureReason)
	p.handleMITM(tunnelConn, rawHello, info, host, port)
}

func (p *SelectiveProxy) defaultDialUpstreamTCP(ctx context.Context, host, port string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   upstreamDialTimeout,
		KeepAlive: 30 * time.Second,
	}
	if p.cfg.AllowPrivateUpstream {
		return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("resolve upstream %s: %w", host, err)
	}
	var allowed []net.IP
	for _, a := range addrs {
		if isPublicRoutableIP(a.IP) {
			allowed = append(allowed, a.IP)
		}
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("upstream %s resolved to no public routable IP", host)
	}
	var lastErr error
	for _, ip := range allowed {
		conn, derr := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if derr == nil {
			return conn, nil
		}
		lastErr = derr
	}
	return nil, lastErr
}

func isPublicRoutableIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	// Block CGNAT 100.64.0.0/10 (Tailscale / carrier-grade NAT) as upstream target.
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return false
		}
	}
	return true
}

func (p *SelectiveProxy) handlePassthrough(clientConn net.Conn, rawHello []byte, host, port string) {
	ctx, cancel := context.WithTimeout(context.Background(), upstreamDialTimeout)
	upstream, err := p.dialUpstreamTCP(ctx, host, port)
	cancel()
	if err != nil {
		p.logger.Printf("proxy: passthrough dial %s:%s failed: %v", host, port, err)
		return
	}
	defer upstream.Close()

	if len(rawHello) > 0 {
		if _, err := upstream.Write(rawHello); err != nil {
			return
		}
	}
	spliceConns(clientConn, upstream)
}

func (p *SelectiveProxy) handleMITM(clientConn net.Conn, rawHello []byte, info *ClientHelloInfo, host, port string) {
	leafCert, err := p.ca.CertForHost(host)
	if err != nil {
		p.logger.Printf("proxy: mint cert for %s failed: %v", host, err)
		return
	}

	replayConn := &prefixConn{Conn: clientConn, prefix: rawHello}
	clientTLS := tls.Server(replayConn, &tls.Config{
		Certificates: []tls.Certificate{*leafCert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
	})

	hsCtx, hsCancel := context.WithTimeout(context.Background(), mitmHandshakeTimeout)
	err = clientTLS.HandshakeContext(hsCtx)
	hsCancel()
	if err != nil {
		p.maybeAutoLearnPassthrough(info, "tls_handshake", err)
		return
	}
	defer clientTLS.Close()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), upstreamDialTimeout)
	rawUpstream, err := p.dialUpstreamTCP(dialCtx, host, port)
	dialCancel()
	if err != nil {
		p.logger.Printf("proxy: mitm dial upstream %s:%s failed: %v", host, port, err)
		return
	}
	upstreamTLS := tls.Client(rawUpstream, p.upstreamTLSCfg(host))
	upHsCtx, upHsCancel := context.WithTimeout(context.Background(), upstreamDialTimeout)
	if err := upstreamTLS.HandshakeContext(upHsCtx); err != nil {
		upHsCancel()
		_ = rawUpstream.Close()
		p.logger.Printf("proxy: mitm upstream TLS handshake %s failed: %v", host, err)
		return
	}
	upHsCancel()
	defer upstreamTLS.Close()

	clientBR := bufio.NewReaderSize(clientTLS, 16*1024)
	upstreamBR := bufio.NewReaderSize(upstreamTLS, 16*1024)

	for reqNum := 0; ; reqNum++ {
		timeout := keepAliveReadTimeout
		if reqNum == 0 {
			timeout = firstRequestReadTimeout
		}
		_ = clientTLS.SetReadDeadline(time.Now().Add(timeout))
		req, err := http.ReadRequest(clientBR)
		_ = clientTLS.SetReadDeadline(time.Time{})
		if err != nil {
			if reqNum == 0 {
				p.maybeAutoLearnPassthrough(info, "post_handshake_read", err)
			}
			return
		}

		// Proven CA-trusting client (valid HTTP request received over MITM TLS).
		p.registry.MarkVerified(info.Fingerprint, p.now())

		reqPath := req.URL.Path
		authIssue := isAuthIssuePath(reqPath)
		meta := extractProxyMetadata(host, req.Header, req.URL.Query())

		// Passive read-only header sniff on non-auth, non-streaming REST requests.
		if !authIssue && !isExcludedSniffPath(reqPath) && !isStreamingOrUpgradeRequest(req.Header) {
			if tok := strings.TrimSpace(req.Header.Get("xtcl-access-token")); tok != "" && len(tok) <= maxTokenLen {
				p.captureHeaderToken(tok, meta)
			}
		}

		// Suppress Go's automatic "Go-http-client/1.1" injection when client omitted User-Agent.
		if _, hasUA := req.Header["User-Agent"]; !hasUA {
			req.Header["User-Agent"] = []string{""}
		}

		if err := req.Write(upstreamTLS); err != nil {
			_ = req.Body.Close()
			return
		}
		_ = req.Body.Close()

		resp, err := http.ReadResponse(upstreamBR, req)
		if err != nil {
			return
		}

		// Handle HTTP Upgrade (e.g. WebSocket over Flutter) via raw bidirectional splice.
		if resp.StatusCode == http.StatusSwitchingProtocols {
			if err := writeResponseHeaders(clientTLS, resp, false); err != nil {
				_ = resp.Body.Close()
				return
			}
			_ = resp.Body.Close()
			spliceBuffered(clientTLS, clientBR, upstreamTLS, upstreamBR)
			return
		}

		var authCapture *limitedBuffer
		if authIssue && resp.StatusCode == http.StatusOK {
			authCapture = &limitedBuffer{limit: maxAuthResponseCapture}
		}

		fwdErr := forwardHTTPResponse(clientTLS, req.Method, resp, authCapture)
		_ = resp.Body.Close()
		if fwdErr != nil {
			return
		}

		if authCapture != nil && authCapture.buf.Len() > 0 && !authCapture.overflowed {
			p.captureAuthResponse(reqPath, resp.Header.Get("Content-Encoding"), authCapture.buf.Bytes(), meta)
		}

		if req.Close || resp.Close || !req.ProtoAtLeast(1, 1) || !resp.ProtoAtLeast(1, 1) {
			return
		}
	}
}

func (p *SelectiveProxy) maybeAutoLearnPassthrough(info *ClientHelloInfo, stage string, err error) {
	if info == nil || info.Fingerprint == "" || err == nil {
		return
	}
	certReject := isCertRejectionError(err)
	verified := p.registry.IsVerified(info.Fingerprint)

	// A previously verified CA-trusting fingerprint is only overridden by an explicit
	// TLS certificate alert; an unverified fingerprint also auto-learns on immediate
	// EOF/close right after ServerHello/Certificate.
	if verified && !certReject {
		return
	}
	if !certReject && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !isConnResetError(err) {
		return
	}
	reason := stage
	if certReject {
		reason = stage + ":cert_rejected"
	} else {
		reason = stage + ":aborted"
	}
	newlyLearned, persistErr := p.registry.MarkPassthrough(info, reason, p.now())
	if newlyLearned {
		p.autoLearnedCount.Add(1)
		p.logger.Printf("proxy: auto-learned passthrough fp=%s ciphers=%d alpn=%v reason=%s",
			info.Fingerprint, len(info.CipherSuites), info.ALPN, reason)
	}
	if persistErr != nil {
		p.logger.Printf("proxy: failed to persist passthrough fingerprint %s: %v", info.Fingerprint, persistErr)
	}
}

func isConnResetError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "closed by the remote host")
}

type proxyMetadata struct {
	baseURL       string
	region        string
	deviceID      string
	accountID     int64
	clientHeaders map[string]string
}

func extractProxyMetadata(host string, hdr http.Header, query url.Values) proxyMetadata {
	raw := make(map[string]string, len(hdr))
	for k, vals := range hdr {
		if len(vals) == 0 {
			continue
		}
		v := strings.TrimSpace(vals[0])
		if v != "" {
			raw[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	clientHeaders := filterClientHeaders(raw)
	region := raw["region"]
	deviceID := firstNonEmptyString(raw["device-code"], raw["device-id"], raw["deviceid"], raw["device_id"])

	var accountID int64
	for _, hName := range accountIDHeaderNames {
		if id := parsePositiveInt64(raw[hName]); id > 0 {
			accountID = id
			break
		}
	}
	if accountID == 0 && query != nil {
		accountID = parsePositiveInt64(query.Get("accountId"))
	}

	baseURL := ""
	if rayNeoAPIHostRe.MatchString(host) {
		baseURL = "https://" + strings.ToLower(host)
	}
	return proxyMetadata{
		baseURL:       baseURL,
		region:        region,
		deviceID:      deviceID,
		accountID:     accountID,
		clientHeaders: clientHeaders,
	}
}

func (p *SelectiveProxy) captureHeaderToken(token string, meta proxyMetadata) {
	now := p.now().UTC()
	// Fast-path: avoid redundant disk persistence when token & metadata are already synced.
	if cur := p.store.Get(); cur != nil && cur.AccessToken == token && !metadataDiffers(cur, meta) {
		return
	}
	resp, status, errMsg, err := p.store.Upsert(postTokenRequest{
		AccessToken:   token,
		CapturedAt:    formatUTCSeconds(now),
		Source:        "proxy:header",
		BaseURL:       meta.baseURL,
		Region:        meta.region,
		AccountID:     meta.accountID,
		DeviceID:      meta.deviceID,
		ClientHeaders: meta.clientHeaders,
	}, now)
	if err != nil || status != http.StatusOK {
		p.logger.Printf("proxy: header token upsert failed status=%d msg=%q err=%v", status, errMsg, err)
		return
	}
	if resp.Updated {
		p.tokensCaptured.Add(1)
		p.logger.Printf("proxy: synced proxy:header rev=%d fp=%s expires_at=%s estimated=%t",
			resp.Revision, resp.TokenFP, resp.ExpiresAt, resp.ExpiresEstimated)
	}
}

// authResponseEnvelope intentionally omits refreshToken / refresh_token so refresh
// tokens are never parsed, stored, logged, or transmitted.
type authResponseEnvelope struct {
	Code *int `json:"code"`
	Data struct {
		Token     string          `json:"token"`
		ExpiresIn json.RawMessage `json:"expiresIn"`
		AccountID json.RawMessage `json:"accountId"`
		Phone     string          `json:"phone"`
		Mobile    string          `json:"mobile"`
		Email     string          `json:"email"`
		UserInfo  *struct {
			AccountID json.RawMessage `json:"accountId"`
			Phone     string          `json:"phone"`
			Mobile    string          `json:"mobile"`
			Email     string          `json:"email"`
		} `json:"userInfo"`
	} `json:"data"`
}

func (p *SelectiveProxy) captureAuthResponse(reqPath, contentEncoding string, rawBody []byte, meta proxyMetadata) {
	body := rawBody
	if strings.Contains(strings.ToLower(contentEncoding), "gzip") {
		gz, err := gzip.NewReader(bytes.NewReader(rawBody))
		if err != nil {
			return
		}
		decompressed, err := io.ReadAll(io.LimitReader(gz, maxAuthGzipDecompressed+1))
		_ = gz.Close()
		if err != nil || len(decompressed) > maxAuthGzipDecompressed {
			return
		}
		body = decompressed
	}

	var env authResponseEnvelope
	if err := json.Unmarshal(bytes.TrimSpace(body), &env); err != nil {
		return
	}
	if env.Code != nil && *env.Code != 0 {
		return
	}
	token := strings.TrimSpace(env.Data.Token)
	if token == "" || len(token) > maxTokenLen {
		return
	}
	expiresIn := parseJSONPositiveInt64(env.Data.ExpiresIn)
	accountID := parseJSONPositiveInt64(env.Data.AccountID)
	if accountID == 0 && env.Data.UserInfo != nil {
		accountID = parseJSONPositiveInt64(env.Data.UserInfo.AccountID)
	}
	if accountID == 0 {
		accountID = meta.accountID
	}
	account := firstNonEmptyString(env.Data.Phone, env.Data.Mobile, env.Data.Email)
	if account == "" && env.Data.UserInfo != nil {
		account = firstNonEmptyString(env.Data.UserInfo.Phone, env.Data.UserInfo.Mobile, env.Data.UserInfo.Email)
	}
	account = strings.TrimPrefix(account, "+86-")

	source := "proxy:login"
	if isRefreshPath(reqPath) {
		source = "proxy:refresh"
	}

	now := p.now().UTC()
	resp, status, errMsg, err := p.store.Upsert(postTokenRequest{
		AccessToken:   token,
		ExpiresIn:     expiresIn,
		CapturedAt:    formatUTCSeconds(now),
		Source:        source,
		BaseURL:       meta.baseURL,
		Region:        meta.region,
		Account:       account,
		AccountID:     accountID,
		DeviceID:      meta.deviceID,
		ClientHeaders: meta.clientHeaders,
	}, now)
	if err != nil || status != http.StatusOK {
		p.logger.Printf("proxy: auth response upsert failed source=%s status=%d msg=%q err=%v", source, status, errMsg, err)
		return
	}
	if resp.Updated {
		p.tokensCaptured.Add(1)
		p.logger.Printf("proxy: synced %s rev=%d fp=%s ttl=%ds expires_at=%s",
			source, resp.Revision, resp.TokenFP, expiresIn, resp.ExpiresAt)
	}
}

func metadataDiffers(cur *TokenState, meta proxyMetadata) bool {
	if meta.baseURL != "" && cur.BaseURL != meta.baseURL {
		return true
	}
	if meta.region != "" && cur.Region != meta.region {
		return true
	}
	if meta.deviceID != "" && cur.DeviceID != meta.deviceID {
		return true
	}
	if meta.accountID > 0 && cur.AccountID != meta.accountID {
		return true
	}
	for k, v := range meta.clientHeaders {
		if cur.ClientHeaders[k] != v {
			return true
		}
	}
	return false
}

func normalizeURLPath(p string) string {
	if decoded, err := url.PathUnescape(p); err == nil {
		p = decoded
	}
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	return strings.ToLower(p)
}

func isRefreshPath(p string) bool {
	return strings.Contains(normalizeURLPath(p), "/token/refresh")
}

func isAuthIssuePath(p string) bool {
	norm := normalizeURLPath(p)
	if norm == "" {
		return false
	}
	if strings.Contains(norm, "/token/refresh") || strings.Contains(norm, "/quicklogin") {
		return true
	}
	return strings.HasSuffix(norm, "/login") || strings.Contains(norm, "/login/")
}

// isExcludedSniffPath mirrors rayneo-token-sync.js defense-in-depth exclusions:
// never sniff xtcl-access-token on /authapi/token/refresh (carries refreshToken!)
// or on auth/voice/AI-streaming paths.
func isExcludedSniffPath(p string) bool {
	norm := normalizeURLPath(p)
	if norm == "" {
		return true
	}
	if strings.Contains(norm, "/token/refresh") ||
		strings.Contains(norm, "/authapi/token/refresh") ||
		strings.Contains(norm, "/identify/quicklogin") ||
		strings.Contains(norm, "/identify/common/sendverifycode") ||
		strings.Contains(norm, "/quicklogin") ||
		strings.HasSuffix(norm, "/login") || strings.Contains(norm, "/login/") {
		return true
	}
	if norm == "/voice" || strings.HasPrefix(norm, "/voice/") ||
		norm == "/nlp" || strings.HasPrefix(norm, "/nlp/") ||
		norm == "/asr" || strings.HasPrefix(norm, "/asr/") ||
		strings.Contains(norm, "/clsapi/aichat") ||
		norm == "/ws" || strings.HasPrefix(norm, "/ws/") ||
		strings.Contains(norm, "/websocket") ||
		strings.Contains(norm, "/sse") || strings.Contains(norm, "/stream") {
		return true
	}
	return false
}

func isStreamingOrUpgradeRequest(h http.Header) bool {
	if h.Get("Upgrade") != "" || h.Get("Sec-WebSocket-Key") != "" || h.Get("Sec-WebSocket-Version") != "" {
		return true
	}
	return strings.Contains(strings.ToLower(h.Get("Accept")), "text/event-stream")
}

type limitedBuffer struct {
	buf        bytes.Buffer
	limit      int
	overflowed bool
}

func (l *limitedBuffer) WriteBytes(p []byte) {
	if l == nil || l.overflowed {
		return
	}
	if l.buf.Len()+len(p) > l.limit {
		l.overflowed = true
		l.buf.Reset()
		return
	}
	_, _ = l.buf.Write(p)
}

func responseHasNoBody(reqMethod string, statusCode int) bool {
	if reqMethod == http.MethodHead {
		return true
	}
	if statusCode >= 100 && statusCode < 200 {
		return true
	}
	return statusCode == http.StatusNoContent || statusCode == http.StatusNotModified
}

func hasChunkedEncoding(te []string) bool {
	for _, v := range te {
		if strings.EqualFold(strings.TrimSpace(v), "chunked") {
			return true
		}
	}
	return false
}

func writeResponseHeaders(dst io.Writer, resp *http.Response, emitChunked bool) error {
	var hdrBuf bytes.Buffer
	status := resp.Status
	if status == "" {
		status = fmt.Sprintf("%03d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	protoMajor, protoMinor := resp.ProtoMajor, resp.ProtoMinor
	if protoMajor == 0 {
		protoMajor, protoMinor = 1, 1
	}
	fmt.Fprintf(&hdrBuf, "HTTP/%d.%d %s\r\n", protoMajor, protoMinor, status)
	if err := resp.Header.Write(&hdrBuf); err != nil {
		return err
	}
	if emitChunked && resp.Header.Get("Transfer-Encoding") == "" {
		hdrBuf.WriteString("Transfer-Encoding: chunked\r\n")
	}
	hdrBuf.WriteString("\r\n")
	_, err := dst.Write(hdrBuf.Bytes())
	return err
}

// forwardHTTPResponse streams resp back to dst with zero buffering delay (preserving
// SSE / chunked streaming fidelity) while optionally teeing up to capture.limit bytes.
func forwardHTTPResponse(dst io.Writer, reqMethod string, resp *http.Response, capture *limitedBuffer) error {
	noBody := responseHasNoBody(reqMethod, resp.StatusCode)
	chunked := !noBody && hasChunkedEncoding(resp.TransferEncoding)

	if err := writeResponseHeaders(dst, resp, chunked); err != nil {
		return err
	}
	if noBody || resp.Body == nil {
		return nil
	}

	var bodyDst io.Writer = dst
	var cw io.WriteCloser
	if chunked {
		cw = httputil.NewChunkedWriter(dst)
		bodyDst = cw
	}

	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if capture != nil {
				capture.WriteBytes(chunk)
			}
			if _, werr := bodyDst.Write(chunk); werr != nil {
				return werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return rerr
		}
	}

	if cw != nil {
		if err := cw.Close(); err != nil {
			return err
		}
		var trailerBuf bytes.Buffer
		if len(resp.Trailer) > 0 {
			if err := resp.Trailer.Write(&trailerBuf); err != nil {
				return err
			}
		}
		trailerBuf.WriteString("\r\n")
		if _, err := dst.Write(trailerBuf.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

func spliceBuffered(a net.Conn, aBR *bufio.Reader, b net.Conn, bBR *bufio.Reader) {
	var ca net.Conn = a
	if n := aBR.Buffered(); n > 0 {
		early := make([]byte, n)
		if _, err := io.ReadFull(aBR, early); err == nil {
			ca = &prefixConn{Conn: a, prefix: early}
		}
	}
	var cb net.Conn = b
	if n := bBR.Buffered(); n > 0 {
		early := make([]byte, n)
		if _, err := io.ReadFull(bBR, early); err == nil {
			cb = &prefixConn{Conn: b, prefix: early}
		}
	}
	spliceConns(ca, cb)
}

func closeWriteOrClose(c net.Conn) {
	underlying := c
	for {
		pc, ok := underlying.(*prefixConn)
		if !ok {
			break
		}
		underlying = pc.Conn
	}
	if cw, ok := underlying.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

func spliceConns(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		closeWriteOrClose(b)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		closeWriteOrClose(a)
	}()
	wg.Wait()
}

func parsePositiveInt64(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parseJSONPositiveInt64(raw json.RawMessage) int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return 0
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	return parsePositiveInt64(s)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
