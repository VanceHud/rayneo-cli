package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// pipeListener is a pure in-memory net.Listener backed by net.Pipe() so all
// end-to-end TLS/HTTP proxy tests run without binding TCP sockets.
type pipeListener struct {
	addr   net.Addr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

func newPipeListener(name string) *pipeListener {
	return &pipeListener{
		addr:   pipeAddr(name),
		conns:  make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

func (l *pipeListener) Dial() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

// buildSyntheticClientHello constructs a valid TLS ClientHello record with
// configurable cipher suites, extensions, ALPN, SNI, and GREASE for testing.
func buildSyntheticClientHello(sni string, ciphers []uint16, alpn []string, extOrder []uint16, includeGREASE bool) []byte {
	var exts bytes.Buffer

	writeExt := func(extType uint16, payload []byte) {
		_ = binary.Write(&exts, binary.BigEndian, extType)
		_ = binary.Write(&exts, binary.BigEndian, uint16(len(payload)))
		exts.Write(payload)
	}

	if includeGREASE {
		writeExt(0x0a0a, nil)
	}

	for _, et := range extOrder {
		switch et {
		case 0x0000: // SNI
			if sni != "" {
				var p bytes.Buffer
				listLen := 1 + 2 + len(sni)
				_ = binary.Write(&p, binary.BigEndian, uint16(listLen))
				p.WriteByte(0) // host_name
				_ = binary.Write(&p, binary.BigEndian, uint16(len(sni)))
				p.WriteString(sni)
				writeExt(0x0000, p.Bytes())
			}
		case 0x000a: // supported_groups
			var p bytes.Buffer
			groups := []uint16{0x001d, 0x0017, 0x0018}
			if includeGREASE {
				groups = append([]uint16{0x2a2a}, groups...)
			}
			_ = binary.Write(&p, binary.BigEndian, uint16(len(groups)*2))
			for _, g := range groups {
				_ = binary.Write(&p, binary.BigEndian, g)
			}
			writeExt(0x000a, p.Bytes())
		case 0x000b: // ec_point_formats
			writeExt(0x000b, []byte{1, 0})
		case 0x0010: // ALPN
			if len(alpn) > 0 {
				var list bytes.Buffer
				for _, proto := range alpn {
					list.WriteByte(byte(len(proto)))
					list.WriteString(proto)
				}
				var p bytes.Buffer
				_ = binary.Write(&p, binary.BigEndian, uint16(list.Len()))
				p.Write(list.Bytes())
				writeExt(0x0010, p.Bytes())
			}
		case 0x002b: // supported_versions
			var p bytes.Buffer
			vers := []uint16{0x0304, 0x0303}
			if includeGREASE {
				vers = append([]uint16{0x4a4a}, vers...)
			}
			p.WriteByte(byte(len(vers) * 2))
			for _, v := range vers {
				_ = binary.Write(&p, binary.BigEndian, v)
			}
			writeExt(0x002b, p.Bytes())
		default:
			writeExt(et, []byte{0x01, 0x02})
		}
	}

	var body bytes.Buffer
	_ = binary.Write(&body, binary.BigEndian, uint16(0x0303)) // legacy_version TLS 1.2
	body.Write(make([]byte, 32))                              // random
	body.WriteByte(0)                                         // session_id_len = 0

	allCiphers := append([]uint16(nil), ciphers...)
	if includeGREASE {
		allCiphers = append([]uint16{0x1a1a}, allCiphers...)
	}
	_ = binary.Write(&body, binary.BigEndian, uint16(len(allCiphers)*2))
	for _, cs := range allCiphers {
		_ = binary.Write(&body, binary.BigEndian, cs)
	}
	body.Write([]byte{1, 0}) // compression_methods = [null]
	_ = binary.Write(&body, binary.BigEndian, uint16(exts.Len()))
	body.Write(exts.Bytes())

	var hs bytes.Buffer
	hs.WriteByte(tlsHandshakeClientHello)
	hsLen := body.Len()
	hs.Write([]byte{byte(hsLen >> 16), byte(hsLen >> 8), byte(hsLen)})
	hs.Write(body.Bytes())

	var rec bytes.Buffer
	rec.WriteByte(tlsRecordTypeHandshake)
	_ = binary.Write(&rec, binary.BigEndian, uint16(0x0301))
	_ = binary.Write(&rec, binary.BigEndian, uint16(hs.Len()))
	rec.Write(hs.Bytes())
	return rec.Bytes()
}

func TestClientHelloParserAndHeuristics(t *testing.T) {
	// 1. OpenSSL 3.x-like ClientHello (DHE suite + AES256-first TLS 1.3 + no ALPN + no GREASE).
	opensslCiphers := []uint16{
		0x1302, 0x1303, 0x1301,
		0xc02c, 0xc030, 0x009f, 0xcca9, 0xcca8, 0xccaa, 0xc02b, 0xc02f, 0x009e,
	}
	rawOpenSSL := buildSyntheticClientHello("xr-api-p.rayneo.cn", opensslCiphers, nil, []uint16{0x0000, 0x000a, 0x000b, 0x002b}, false)

	c1, c2 := net.Pipe()
	go func() {
		_, _ = c1.Write(rawOpenSSL)
		_ = c1.Close()
	}()
	info, rawRead, err := readClientHello(c2, 2*time.Second)
	_ = c2.Close()
	if err != nil {
		t.Fatalf("readClientHello failed: %v", err)
	}
	if !bytes.Equal(rawRead, rawOpenSSL) {
		t.Fatalf("raw bytes mismatch: got %d want %d", len(rawRead), len(rawOpenSSL))
	}
	if info.SNI != "xr-api-p.rayneo.cn" {
		t.Fatalf("SNI = %q, want xr-api-p.rayneo.cn", info.SNI)
	}
	if !info.HasDHE {
		t.Fatalf("expected HasDHE=true for OpenSSL ClientHello")
	}
	if pinned, reason := info.LooksPinnedOpenSSL(); !pinned {
		t.Fatalf("expected OpenSSL ClientHello to trigger pinned heuristic, got false")
	} else if !strings.Contains(reason, "dhe") {
		t.Fatalf("unexpected heuristic reason: %q", reason)
	}

	// 2. OpenSSL 3.x TLS 1.3 order without DHE (no GREASE, no ALPN, 0x1302 then 0x1303).
	rawOpenSSLNoDHE := buildSyntheticClientHello("xr-api-p.rayneo.cn", []uint16{0x1302, 0x1303, 0x1301, 0xc02f}, nil, []uint16{0x0000, 0x002b}, false)
	infoNoDHE, err := parseClientHelloHandshake(rawOpenSSLNoDHE[5:], 0x0301)
	if err != nil {
		t.Fatalf("parse OpenSSL no-DHE: %v", err)
	}
	if pinned, reason := infoNoDHE.LooksPinnedOpenSSL(); !pinned || !strings.Contains(reason, "tls13_order") {
		t.Fatalf("expected tls13_order heuristic, got pinned=%t reason=%q", pinned, reason)
	}

	// 3. Flutter dart:io (BoringSSL) ClientHello: AES128-first, compact suites, no DHE.
	boringCiphers := []uint16{
		0x1301, 0x1302, 0x1303,
		0xc02b, 0xc02f, 0xc02c, 0xc030, 0xcca9, 0xcca8, 0xc013, 0xc014,
	}
	rawBoring1 := buildSyntheticClientHello("xr-api-p.rayneo.cn", boringCiphers, []string{"http/1.1"}, []uint16{0x0000, 0x000a, 0x000b, 0x0010, 0x002b}, true)
	rawBoring2 := buildSyntheticClientHello("xr-api-p.rayneo.cn", boringCiphers, []string{"http/1.1"}, []uint16{0x002b, 0x0010, 0x0000, 0x000b, 0x000a}, true)

	b1, err := parseClientHelloHandshake(rawBoring1[5:], 0x0301)
	if err != nil {
		t.Fatalf("parse BoringSSL 1: %v", err)
	}
	b2, err := parseClientHelloHandshake(rawBoring2[5:], 0x0301)
	if err != nil {
		t.Fatalf("parse BoringSSL 2: %v", err)
	}
	if pinned, reason := b1.LooksPinnedOpenSSL(); pinned {
		t.Fatalf("BoringSSL ClientHello falsely flagged as pinned OpenSSL: %s", reason)
	}
	if b1.Fingerprint != b2.Fingerprint {
		t.Fatalf("expected extension-order-invariant fingerprint: %q vs %q", b1.Fingerprint, b2.Fingerprint)
	}
	if b1.Fingerprint == info.Fingerprint {
		t.Fatalf("expected distinct fingerprints for BoringSSL and OpenSSL")
	}

	// 4. Fragmented ClientHello across 2 TLS records.
	hs := rawBoring1[5:]
	split := len(hs) / 2
	var fragRec bytes.Buffer
	fragRec.WriteByte(tlsRecordTypeHandshake)
	_ = binary.Write(&fragRec, binary.BigEndian, uint16(0x0301))
	_ = binary.Write(&fragRec, binary.BigEndian, uint16(split))
	fragRec.Write(hs[:split])
	fragRec.WriteByte(tlsRecordTypeHandshake)
	_ = binary.Write(&fragRec, binary.BigEndian, uint16(0x0301))
	_ = binary.Write(&fragRec, binary.BigEndian, uint16(len(hs)-split))
	fragRec.Write(hs[split:])

	fc1, fc2 := net.Pipe()
	go func() {
		_, _ = fc1.Write(fragRec.Bytes())
		_ = fc1.Close()
	}()
	fInfo, fRaw, err := readClientHello(fc2, 2*time.Second)
	_ = fc2.Close()
	if err != nil {
		t.Fatalf("fragmented readClientHello failed: %v", err)
	}
	if !bytes.Equal(fRaw, fragRec.Bytes()) {
		t.Fatalf("fragmented raw bytes not preserved verbatim")
	}
	if fInfo.Fingerprint != b1.Fingerprint {
		t.Fatalf("fragmented fingerprint mismatch: got %q want %q", fInfo.Fingerprint, b1.Fingerprint)
	}
}

func TestCertAuthorityAppleCompliance(t *testing.T) {
	caDir := filepath.Join(t.TempDir(), "ca")
	ca, created, err := LoadOrCreateCA(caDir)
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	if !created {
		t.Fatalf("expected created=true on first call")
	}

	keyStat, err := os.Stat(ca.keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if keyStat.Mode().Perm() != 0o600 {
		t.Fatalf("CA key perms = %o, want 0600", keyStat.Mode().Perm())
	}

	profBytes, err := os.ReadFile(ca.profilePath)
	if err != nil {
		t.Fatalf("read mobileconfig: %v", err)
	}
	profStr := string(profBytes)
	if !strings.Contains(profStr, "com.apple.security.root") || !strings.Contains(profStr, "RayNeo Token Sync Local CA") {
		t.Fatalf("mobileconfig missing expected Apple root cert payload")
	}

	ca2, created2, err := LoadOrCreateCA(caDir)
	if err != nil {
		t.Fatalf("reload CA: %v", err)
	}
	if created2 {
		t.Fatalf("expected created=false on reload")
	}
	if !bytes.Equal(ca.cert.Raw, ca2.cert.Raw) {
		t.Fatalf("reloaded CA cert differs from original")
	}

	leaf, err := ca.CertForHost("xr-api-p.rayneo.cn")
	if err != nil {
		t.Fatalf("CertForHost allowed host: %v", err)
	}
	if len(leaf.Leaf.DNSNames) != 1 || leaf.Leaf.DNSNames[0] != "xr-api-p.rayneo.cn" {
		t.Fatalf("leaf DNSNames = %v, want [xr-api-p.rayneo.cn]", leaf.Leaf.DNSNames)
	}
	if leaf.Leaf.NotAfter.Sub(leaf.Leaf.NotBefore) > 398*24*time.Hour {
		t.Fatalf("leaf validity exceeds Apple 398-day limit: %v", leaf.Leaf.NotAfter.Sub(leaf.Leaf.NotBefore))
	}
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{
		DNSName:   "xr-api-p.rayneo.cn",
		Roots:     ca.RootCertPool(),
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("leaf verification against Root CA failed: %v", err)
	}

	if _, err := ca.CertForHost("example.com"); err == nil {
		t.Fatalf("expected error minting cert for non-RayNeo host")
	}
}

func TestProxySecurityControls(t *testing.T) {
	for _, bad := range []string{
		"",
		"nocolon",
		":onlypass1234567890",
		"user:short",
		"user:your-strong-random-secret",
		"user:aaaaaaaaaaaaaaaaaaaa",
		"user:replace-with-secret-value",
	} {
		if _, err := ValidateProxyAuth(bad); err == nil {
			t.Fatalf("expected ValidateProxyAuth(%q) to fail", bad)
		}
	}
	if _, err := ValidateProxyAuth("rayneo:Str0ng-Pr0xy-Pass-98765"); err != nil {
		t.Fatalf("expected strong auth to pass, got %v", err)
	}

	for _, blocked := range []string{"127.0.0.1", "::1", "10.0.0.1", "172.16.5.4", "192.168.1.1", "100.64.0.5", "169.254.169.254", "0.0.0.0"} {
		if isPublicRoutableIP(net.ParseIP(blocked)) {
			t.Fatalf("expected IP %s to be blocked as non-public", blocked)
		}
	}
	for _, allowed := range []string{"39.105.190.84", "1.1.1.1", "2606:4700:4700::1111"} {
		if !isPublicRoutableIP(net.ParseIP(allowed)) {
			t.Fatalf("expected public IP %s to be allowed", allowed)
		}
	}

	env := newProxyTestEnv(t, proxyMITMModeSelective, nil)
	defer env.Close()

	if status := env.sendRawProxyRequest("CONNECT xr-api-p.rayneo.cn:443 HTTP/1.1\r\nHost: xr-api-p.rayneo.cn:443\r\n\r\n"); status != 407 {
		t.Fatalf("missing auth status = %d, want 407", status)
	}
	badAuth := base64.StdEncoding.EncodeToString([]byte("rayneo:wrong-password-123456"))
	if status := env.sendRawProxyRequest(fmt.Sprintf("CONNECT xr-api-p.rayneo.cn:443 HTTP/1.1\r\nHost: xr-api-p.rayneo.cn:443\r\nProxy-Authorization: Basic %s\r\n\r\n", badAuth)); status != 407 {
		t.Fatalf("wrong auth status = %d, want 407", status)
	}
	if status := env.sendRawProxyRequest(fmt.Sprintf("GET http://xr-api-p.rayneo.cn/ HTTP/1.1\r\nHost: xr-api-p.rayneo.cn\r\nProxy-Authorization: Basic %s\r\n\r\n", env.authB64)); status != 405 {
		t.Fatalf("non-CONNECT status = %d, want 405", status)
	}
	if status := env.sendRawProxyRequest(fmt.Sprintf("CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\nProxy-Authorization: Basic %s\r\n\r\n", env.authB64)); status != 403 {
		t.Fatalf("disallowed host status = %d, want 403", status)
	}
	if status := env.sendRawProxyRequest(fmt.Sprintf("CONNECT xr-api-p.rayneo.cn:80 HTTP/1.1\r\nHost: xr-api-p.rayneo.cn:80\r\nProxy-Authorization: Basic %s\r\n\r\n", env.authB64)); status != 403 {
		t.Fatalf("disallowed port status = %d, want 403", status)
	}

	// SNI smuggling mismatch -> closed without MITM
	conn := env.dialProxyConnect("xr-api-p.rayneo.cn:443")
	defer conn.Close()
	evilHello := buildSyntheticClientHello("evil.example.com", []uint16{0x1301, 0xc02f}, []string{"http/1.1"}, []uint16{0x0000, 0x0010, 0x002b}, false)
	_, _ = conn.Write(evilHello)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 16)
	if n, err := conn.Read(buf); err == nil && n > 0 {
		t.Fatalf("expected proxy to close connection on mismatched SNI, read %d bytes", n)
	}
}

func TestProxyEndToEndHeaderAuthPostSSEAndUpgrade(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/lifelog/api/v1/events", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "keep-me=1" {
			http.Error(w, "missing cookie", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"code":0,"data":{"events":["ok"]}}`)
	})
	mux.HandleFunc("/lifelog/api/v1/calendar", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":0,"echo":%s}`, string(body))
	})
	mux.HandleFunc("/authapi/token/refresh", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("xtcl-access-token") != "SECRET_REFRESH_TOKEN_DO_NOT_STORE" {
			http.Error(w, "missing refresh token", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, `{"code":0,"data":{"token":"fresh-access-tok-002","refreshToken":"NEW_RT_NEVER_STORE","expiresIn":7200,"userInfo":{"accountId":866493446447045,"phone":"+86-13800138000"}}}`)
		_ = gz.Close()
	})
	mux.HandleFunc("/nlp/askAi", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		for i := 1; i <= 3; i++ {
			_, _ = fmt.Fprintf(w, "data: chunk-%d\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
		}
	})
	mux.HandleFunc("/voice/v3", func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", http.StatusInternalServerError)
			return
		}
		c, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err == nil {
			_, _ = rw.WriteString("echo:" + line)
			_ = rw.Flush()
		}
	})

	env := newProxyTestEnv(t, proxyMITMModeSelective, mux)
	defer env.Close()

	flutterClient := env.newHTTPClient(env.ca.RootCertPool())

	// 1. Business GET with xtcl-access-token + safe & sensitive headers.
	req, _ := http.NewRequest(http.MethodGet, "https://xr-api-p.rayneo.cn/lifelog/api/v1/events?accountId=866493446447045", nil)
	req.Header.Set("xtcl-access-token", "header-access-tok-001")
	req.Header.Set("user-agent", "Dart/3.11 (dart:io)")
	req.Header.Set("platform", "ios")
	req.Header.Set("device-id", "dev-ios-123")
	req.Header.Set("region", "cn")
	req.Header.Set("Cookie", "keep-me=1")
	req.Header.Set("Authorization", "TCL1-HMAC-SHA256 sig-secret")
	resp, err := flutterClient.Do(req)
	if err != nil {
		t.Fatalf("GET events via proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"events":["ok"]`) {
		t.Fatalf("unexpected events response: status=%d body=%s", resp.StatusCode, string(body))
	}

	st := env.store.Get()
	if st == nil || st.AccessToken != "header-access-tok-001" || st.Source != "proxy:header" || !st.ExpiresEstimated {
		t.Fatalf("unexpected store state after header capture: %+v", st)
	}
	if st.AccountID != 866493446447045 || st.DeviceID != "dev-ios-123" || st.Region != "cn" || st.BaseURL != "https://xr-api-p.rayneo.cn" {
		t.Fatalf("unexpected metadata: %+v", st)
	}
	if st.ClientHeaders["platform"] != "ios" || st.ClientHeaders["cookie"] != "" || st.ClientHeaders["authorization"] != "" {
		t.Fatalf("client headers allowlist violated: %+v", st.ClientHeaders)
	}

	// 2. POST body fidelity (must arrive untouched at upstream).
	postReq, _ := http.NewRequest(http.MethodPost, "https://xr-api-p.rayneo.cn/lifelog/api/v1/calendar", strings.NewReader(`{"startYearMonth":202611}`))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("xtcl-access-token", "header-access-tok-001")
	postResp, err := flutterClient.Do(postReq)
	if err != nil {
		t.Fatalf("POST calendar via proxy: %v", err)
	}
	postBody, _ := io.ReadAll(postResp.Body)
	_ = postResp.Body.Close()
	if !strings.Contains(string(postBody), `"startYearMonth":202611`) {
		t.Fatalf("POST body corrupted: %s", string(postBody))
	}

	// 3. Gzipped /authapi/token/refresh response capture — NEVER store refreshToken!
	refReq, _ := http.NewRequest(http.MethodPost, "https://xr-api-p.rayneo.cn/authapi/token/refresh", nil)
	refReq.Header.Set("xtcl-access-token", "SECRET_REFRESH_TOKEN_DO_NOT_STORE")
	refReq.Header.Set("Accept-Encoding", "gzip")
	refResp, err := flutterClient.Do(refReq)
	if err != nil {
		t.Fatalf("POST refresh via proxy: %v", err)
	}
	refRaw, _ := io.ReadAll(refResp.Body)
	_ = refResp.Body.Close()
	if refResp.StatusCode != 200 || len(refRaw) == 0 {
		t.Fatalf("unexpected refresh response: status=%d len=%d", refResp.StatusCode, len(refRaw))
	}

	st = waitForToken(t, env.store, "fresh-access-tok-002", 2*time.Second)
	if st == nil || st.AccessToken != "fresh-access-tok-002" || st.Source != "proxy:refresh" || st.ExpiresEstimated {
		t.Fatalf("unexpected store state after refresh capture: %+v", st)
	}
	if st.Account != "13800138000" {
		t.Fatalf("expected stripped phone 13800138000, got %q", st.Account)
	}
	stateDisk, _ := os.ReadFile(env.statePath)
	if strings.Contains(string(stateDisk), "SECRET_REFRESH_TOKEN") || strings.Contains(string(stateDisk), "NEW_RT_NEVER_STORE") {
		t.Fatalf("CRITICAL: refresh token leaked into persisted state!")
	}

	// 4. SSE streaming on /nlp/askAi: chunks stream cleanly and token header is NOT sniffed.
	sseReq, _ := http.NewRequest(http.MethodGet, "https://xr-api-p.rayneo.cn/nlp/askAi", nil)
	sseReq.Header.Set("Accept", "text/event-stream")
	sseReq.Header.Set("xtcl-access-token", "SHOULD_NOT_SNIFF_SSE_TOK")
	sseResp, err := flutterClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET SSE via proxy: %v", err)
	}
	sseBody, _ := io.ReadAll(sseResp.Body)
	_ = sseResp.Body.Close()
	if !strings.Contains(string(sseBody), "data: chunk-1") || !strings.Contains(string(sseBody), "data: chunk-3") {
		t.Fatalf("SSE chunks missing: %q", string(sseBody))
	}
	if cur := env.store.Get(); cur.AccessToken != "fresh-access-tok-002" {
		t.Fatalf("SSE request token should not have been sniffed, got %q", cur.AccessToken)
	}

	// 5. HTTP 101 WebSocket Upgrade bidirectional splice even over Flutter connection.
	rawConn := env.dialProxyConnect("xr-api-p.rayneo.cn:443")
	defer rawConn.Close()
	tlsConn := tls.Client(rawConn, &tls.Config{
		ServerName: "xr-api-p.rayneo.cn",
		RootCAs:    env.ca.RootCertPool(),
		NextProtos: []string{"http/1.1"},
	})
	if err := tlsConn.Handshake(); err != nil {
		t.Fatalf("upgrade TLS handshake: %v", err)
	}
	_, _ = io.WriteString(tlsConn, "GET /voice/v3 HTTP/1.1\r\nHost: xr-api-p.rayneo.cn\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
	br := bufio.NewReader(tlsConn)
	upResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil || upResp.StatusCode != 101 {
		t.Fatalf("expected 101 Switching Protocols, got resp=%+v err=%v", upResp, err)
	}
	_, _ = io.WriteString(tlsConn, "hello-ws\n")
	echoLine, err := br.ReadString('\n')
	if err != nil || echoLine != "echo:hello-ws\n" {
		t.Fatalf("expected websocket splice echo, got %q err=%v", echoLine, err)
	}
	_ = tlsConn.Close()
	_ = rawConn.Close()
}

func TestProxyOpenSSLHeuristicPassthrough(t *testing.T) {
	env := newProxyTestEnv(t, proxyMITMModeSelective, nil)
	defer env.Close()

	rawUpstreamLn := newPipeListener("raw-upstream")
	defer rawUpstreamLn.Close()

	var receivedRaw []byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := rawUpstreamLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4096)
		n, _ := c.Read(buf)
		receivedRaw = append([]byte(nil), buf[:n]...)
		_, _ = io.WriteString(c, "RAW_UPSTREAM_SERVER_HELLO")
	}()

	env.proxy.dialUpstreamTCP = func(ctx context.Context, host, port string) (net.Conn, error) {
		return rawUpstreamLn.Dial()
	}

	opensslHello := buildSyntheticClientHello(
		"xr-api-p.rayneo.cn",
		[]uint16{0x1302, 0x1303, 0x1301, 0x009f, 0x009e, 0xc02f},
		nil,
		[]uint16{0x0000, 0x000a, 0x000b, 0x002b},
		false,
	)
	conn := env.dialProxyConnect("xr-api-p.rayneo.cn:443")
	defer conn.Close()
	if _, err := conn.Write(opensslHello); err != nil {
		t.Fatalf("write openssl hello: %v", err)
	}
	reply := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := conn.Read(reply)
	if err != nil {
		t.Fatalf("read passthrough reply: %v", err)
	}
	_ = conn.Close()
	<-done

	if string(reply[:n]) != "RAW_UPSTREAM_SERVER_HELLO" {
		t.Fatalf("expected raw upstream reply, got %q", string(reply[:n]))
	}
	if !bytes.Equal(receivedRaw, opensslHello) {
		t.Fatalf("expected OpenSSL ClientHello forwarded byte-for-byte to upstream")
	}
	snap := env.proxy.Status()
	if snap.Stats.PassthroughHeuristic != 1 || snap.Stats.MITMSessions != 0 {
		t.Fatalf("expected 1 heuristic passthrough and 0 MITM sessions, got %+v", snap.Stats)
	}
}

func TestProxyAutoLearnPinnedClient(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/voice/v3", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "pinned-upstream-ok")
	})
	env := newProxyTestEnv(t, proxyMITMModeSelective, mux)
	defer env.Close()

	// Pinned client trusts ONLY upstream's real CA (NOT our MITM CA!) and uses standard Go TLS
	// (so Layer 1 OpenSSL heuristic does NOT match — exercises Layer 2 auto-learning!).
	pinnedClient := env.newHTTPClient(env.upstreamRootPool)

	// Attempt 1: proxy tries MITM -> pinned client rejects MITM cert -> proxy auto-learns fingerprint!
	if _, err := pinnedClient.Get("https://xr-api-p.rayneo.cn/voice/v3"); err == nil {
		t.Fatalf("expected first attempt from unknown pinned client to fail MITM cert verification")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if env.proxy.Status().Stats.AutoLearnedCount >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap := env.proxy.Status()
	if snap.Stats.AutoLearnedCount != 1 || len(snap.PassthroughFingerprints) != 1 {
		t.Fatalf("expected 1 auto-learned passthrough fingerprint, got %+v", snap)
	}

	// Attempt 2: immediate retry MUST succeed via raw TCP passthrough!
	resp, err := pinnedClient.Get("https://xr-api-p.rayneo.cn/voice/v3")
	if err != nil {
		t.Fatalf("expected retry after auto-learning to succeed via passthrough, got %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "pinned-upstream-ok" {
		t.Fatalf("unexpected passthrough body: %q", string(body))
	}
	if env.proxy.Status().Stats.PassthroughLearned < 1 {
		t.Fatalf("expected PassthroughLearned >= 1")
	}

	st, err := os.Stat(env.fpPath)
	if err != nil {
		t.Fatalf("stat fp file: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("fp file perms = %o, want 0600", st.Mode().Perm())
	}
	reloaded, err := NewFingerprintRegistry(env.fpPath)
	if err != nil {
		t.Fatalf("reload FingerprintRegistry: %v", err)
	}
	fps, _ := reloaded.Snapshot()
	if len(fps) != 1 || fps[0].Fingerprint != snap.PassthroughFingerprints[0].Fingerprint {
		t.Fatalf("reloaded fingerprints mismatch: %+v", fps)
	}
}

func TestProxyOnDemandModeAndBrokerControlEndpoints(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/lifelog/api/v1/count", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"count":42}}`)
	})
	env := newProxyTestEnv(t, proxyMITMModeOnDemand, mux)
	defer env.Close()

	baseNow := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	curNow := baseNow
	env.proxy.now = func() time.Time { return curNow }
	env.broker.now = func() time.Time { return curNow }

	// Seed an authoritative token with 2h remaining (well outside 15m capture window).
	_, status, _, err := env.store.Upsert(postTokenRequest{
		AccessToken: "fresh-auth-token-xyz",
		ExpiresIn:   7200,
		Source:      "proxy:refresh",
		BaseURL:     "https://xr-api-p.rayneo.cn",
	}, curNow)
	if err != nil || status != 200 {
		t.Fatalf("seed token failed: status=%d err=%v", status, err)
	}

	// In on-demand mode with fresh authoritative token, a client trusting ONLY real upstream CA
	// succeeds immediately because proxy uses 100% raw TCP passthrough!
	upstreamOnlyClient := env.newHTTPClient(env.upstreamRootPool)
	resp, err := upstreamOnlyClient.Get("https://xr-api-p.rayneo.cn/lifelog/api/v1/count")
	if err != nil {
		t.Fatalf("expected raw TCP passthrough in on-demand fresh-token state, got %v", err)
	}
	_ = resp.Body.Close()
	if env.proxy.Status().Stats.PassthroughOnDemand != 1 || env.proxy.Status().Stats.MITMSessions != 0 {
		t.Fatalf("expected on-demand passthrough, got %+v", env.proxy.Status().Stats)
	}

	// Check GET /v1/proxy/status via Broker HTTP API.
	statusReq := httptest.NewRequest(http.MethodGet, "/v1/proxy/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+env.brokerSecret)
	statusRec := httptest.NewRecorder()
	env.broker.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != 200 {
		t.Fatalf("GET /v1/proxy/status = %d body=%s", statusRec.Code, statusRec.Body.String())
	}
	var statusResp struct {
		OK            bool   `json:"ok"`
		Enabled       bool   `json:"enabled"`
		CaptureActive bool   `json:"capture_active"`
		CaptureReason string `json:"capture_reason"`
	}
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode proxy status: %v", err)
	}
	if !statusResp.OK || !statusResp.Enabled || statusResp.CaptureActive || statusResp.CaptureReason != "token_fresh" {
		t.Fatalf("unexpected proxy status: %+v", statusResp)
	}

	// Arm capture manually via POST /v1/capture -> capture_active flips to true.
	armReq := httptest.NewRequest(http.MethodPost, "/v1/capture", strings.NewReader(`{"duration_seconds":300}`))
	armReq.Header.Set("Authorization", "Bearer "+env.brokerSecret)
	armRec := httptest.NewRecorder()
	env.broker.ServeHTTP(armRec, armReq)
	if armRec.Code != 200 {
		t.Fatalf("POST /v1/capture = %d body=%s", armRec.Code, armRec.Body.String())
	}
	if active, reason := env.proxy.ShouldCapture(curNow); !active || reason != "manual_capture_armed" {
		t.Fatalf("expected manual_capture_armed, got active=%t reason=%q", active, reason)
	}

	// Flutter client trusting MITM CA now gets selectively MITM'd and updates token!
	flutterClient := env.newHTTPClient(env.ca.RootCertPool())
	req, _ := http.NewRequest(http.MethodGet, "https://xr-api-p.rayneo.cn/lifelog/api/v1/count", nil)
	req.Header.Set("xtcl-access-token", "armed-captured-tok-999")
	resp2, err := flutterClient.Do(req)
	if err != nil {
		t.Fatalf("armed capture request failed: %v", err)
	}
	_ = resp2.Body.Close()
	if env.store.Get().AccessToken != "armed-captured-tok-999" {
		t.Fatalf("expected token updated during armed capture, got %q", env.store.Get().AccessToken)
	}

	// Advance clock past arm window and into last 10m before expiry of an authoritative token.
	curNow = baseNow.Add(10 * time.Minute)
	_, _, _, _ = env.store.Upsert(postTokenRequest{
		AccessToken: "fresh-auth-token-2",
		ExpiresIn:   7200,
		Source:      "proxy:refresh",
	}, curNow)
	if active, _ := env.proxy.ShouldCapture(curNow); active {
		t.Fatalf("expected passthrough right after authoritative refresh")
	}
	curNow = curNow.Add(110 * time.Minute)
	if active, reason := env.proxy.ShouldCapture(curNow); !active || reason != "within_refresh_window" {
		t.Fatalf("expected within_refresh_window, got active=%t reason=%q", active, reason)
	}
}

func TestProxyOuterTLSListener(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/lifelog/api/v1/count", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":{"ok":true}}`)
	})

	dir := t.TempDir()
	outerCert, outerKey, outerPool := createTempSelfSignedCert(t, dir, "proxy.test.local")

	env := newProxyTestEnvWithTLS(t, proxyMITMModeSelective, mux, outerCert, outerKey)
	defer env.Close()

	rawOuter, err := env.proxyPipeLn.Dial()
	if err != nil {
		t.Fatalf("dial outer pipe: %v", err)
	}
	outerConn := tls.Client(rawOuter, &tls.Config{
		ServerName: "proxy.test.local",
		RootCAs:    outerPool,
		NextProtos: []string{"http/1.1"},
	})
	if err := outerConn.Handshake(); err != nil {
		t.Fatalf("outer TLS handshake: %v", err)
	}
	defer outerConn.Close()

	_, _ = fmt.Fprintf(outerConn, "CONNECT xr-api-p.rayneo.cn:443 HTTP/1.1\r\nHost: xr-api-p.rayneo.cn:443\r\nProxy-Authorization: Basic %s\r\n\r\n", env.authB64)
	br := bufio.NewReader(outerConn)
	cResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil || cResp.StatusCode != 200 {
		t.Fatalf("outer TLS CONNECT failed: resp=%+v err=%v", cResp, err)
	}

	innerTLS := tls.Client(outerConn, &tls.Config{
		ServerName: "xr-api-p.rayneo.cn",
		RootCAs:    env.ca.RootCertPool(),
		NextProtos: []string{"http/1.1"},
	})
	if err := innerTLS.Handshake(); err != nil {
		t.Fatalf("inner TLS handshake over outer TLS proxy: %v", err)
	}
	_, _ = io.WriteString(innerTLS, "GET /lifelog/api/v1/count HTTP/1.1\r\nHost: xr-api-p.rayneo.cn\r\nxtcl-access-token: outer-tls-token-777\r\nConnection: close\r\n\r\n")
	innerResp, err := http.ReadResponse(bufio.NewReader(innerTLS), &http.Request{Method: http.MethodGet})
	if err != nil || innerResp.StatusCode != 200 {
		t.Fatalf("inner request over outer TLS proxy failed: resp=%+v err=%v", innerResp, err)
	}
	_ = innerResp.Body.Close()
	_ = innerTLS.Close()
	_ = outerConn.Close()

	if st := waitForToken(t, env.store, "outer-tls-token-777", 2*time.Second); st == nil || st.AccessToken != "outer-tls-token-777" {
		t.Fatalf("expected outer-tls-token-777 captured, got %+v", st)
	}
}

func waitForToken(t *testing.T, store *Store, want string, timeout time.Duration) *TokenState {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if st := store.Get(); st != nil && st.AccessToken == want {
			return st
		}
		time.Sleep(5 * time.Millisecond)
	}
	return store.Get()
}

// --- Test Harness ---

type proxyTestEnv struct {
	t                *testing.T
	dir              string
	statePath        string
	fpPath           string
	brokerSecret     string
	authB64          string
	store            *Store
	broker           *Broker
	ca               *CertAuthority
	registry         *FingerprintRegistry
	proxy            *SelectiveProxy
	proxyPipeLn      *pipeListener
	upstreamPipeLn   *pipeListener
	upstreamHTTP     *http.Server
	upstreamRootPool *x509.CertPool
}

func newProxyTestEnv(t *testing.T, mode string, handler http.Handler) *proxyTestEnv {
	return newProxyTestEnvWithTLS(t, mode, handler, "", "")
}

func newProxyTestEnvWithTLS(t *testing.T, mode string, handler http.Handler, tlsCert, tlsKey string) *proxyTestEnv {
	t.Helper()
	if handler == nil {
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"code":0}`)
		})
	}

	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	fpPath := filepath.Join(dir, "passthrough-fingerprints.json")
	caDir := filepath.Join(dir, "ca")

	// Mock HTTPS upstream over an in-memory pipeListener with its own CA (separate from MITM CA).
	upCertFile, upKeyFile, upPool := createTempSelfSignedCert(t, filepath.Join(dir, "upstream-ca"), "xr-api-p.rayneo.cn")
	upTLSCert, err := tls.LoadX509KeyPair(upCertFile, upKeyFile)
	if err != nil {
		t.Fatalf("load upstream cert: %v", err)
	}
	upPipe := newPipeListener("upstream")
	upTLSLn := tls.NewListener(upPipe, &tls.Config{
		Certificates: []tls.Certificate{upTLSCert},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"http/1.1"},
	})
	upSrv := &http.Server{Handler: handler}
	go func() { _ = upSrv.Serve(upTLSLn) }()

	store, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ca, _, err := LoadOrCreateCA(caDir)
	if err != nil {
		t.Fatalf("LoadOrCreateCA: %v", err)
	}
	reg, err := NewFingerprintRegistry(fpPath)
	if err != nil {
		t.Fatalf("NewFingerprintRegistry: %v", err)
	}

	rawAuth := "rayneo:Test-Proxy-Secret-Pass-987654"
	proxyCfg := ProxyConfig{
		ListenAddr:           "127.0.0.1:0",
		Auth:                 rawAuth,
		TLSCertFile:          tlsCert,
		TLSKeyFile:           tlsKey,
		CADir:                caDir,
		FingerprintFile:      fpPath,
		MITMMode:             mode,
		CaptureWindow:        15 * time.Minute,
		AllowPrivateUpstream: true,
	}
	proxy, err := NewSelectiveProxy(proxyCfg, store, ca, reg, nil)
	if err != nil {
		t.Fatalf("NewSelectiveProxy: %v", err)
	}
	proxy.dialUpstreamTCP = func(ctx context.Context, host, port string) (net.Conn, error) {
		return upPipe.Dial()
	}
	proxy.upstreamTLSCfg = func(host string) *tls.Config {
		return &tls.Config{
			ServerName: host,
			RootCAs:    upPool,
			MinVersion: tls.VersionTLS12,
			NextProtos: []string{"http/1.1"},
		}
	}

	proxyPipe := newPipeListener("proxy")
	var serveLn net.Listener = proxyPipe
	if tlsCert != "" {
		reloader, err := newReloadableTLSConfig(tlsCert, tlsKey)
		if err != nil {
			t.Fatalf("reloadable outer TLS: %v", err)
		}
		serveLn = tls.NewListener(proxyPipe, &tls.Config{
			GetCertificate: reloader.GetCertificate,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
		})
	}
	go func() { _ = proxy.Serve(serveLn) }()

	brokerSecret := "0123456789abcdef0123456789abcdef01234567"
	broker := NewBroker(store, brokerSecret, nil)
	broker.proxy = proxy

	return &proxyTestEnv{
		t:                t,
		dir:              dir,
		statePath:        statePath,
		fpPath:           fpPath,
		brokerSecret:     brokerSecret,
		authB64:          base64.StdEncoding.EncodeToString([]byte(rawAuth)),
		store:            store,
		broker:           broker,
		ca:               ca,
		registry:         reg,
		proxy:            proxy,
		proxyPipeLn:      proxyPipe,
		upstreamPipeLn:   upPipe,
		upstreamHTTP:     upSrv,
		upstreamRootPool: upPool,
	}
}

func (e *proxyTestEnv) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = e.proxy.Shutdown(ctx)
	_ = e.upstreamHTTP.Close()
	_ = e.upstreamPipeLn.Close()
}

func (e *proxyTestEnv) newHTTPClient(roots *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				raw := e.dialProxyConnect(addr)
				host, _, _ := net.SplitHostPort(addr)
				tlsConn := tls.Client(raw, &tls.Config{
					ServerName: host,
					RootCAs:    roots,
					MinVersion: tls.VersionTLS12,
					NextProtos: []string{"http/1.1"},
				})
				if err := tlsConn.HandshakeContext(ctx); err != nil {
					_ = raw.Close()
					return nil, err
				}
				return tlsConn, nil
			},
		},
	}
}

func (e *proxyTestEnv) dialProxyConnect(target string) net.Conn {
	e.t.Helper()
	conn, err := e.proxyPipeLn.Dial()
	if err != nil {
		e.t.Fatalf("dial proxy pipe: %v", err)
	}
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, e.authB64)
	if err != nil {
		_ = conn.Close()
		e.t.Fatalf("write CONNECT: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		_ = conn.Close()
		e.t.Fatalf("read CONNECT response: %v", err)
	}
	if resp.StatusCode != 200 {
		_ = conn.Close()
		e.t.Fatalf("CONNECT %s returned HTTP %d", target, resp.StatusCode)
	}
	if n := br.Buffered(); n > 0 {
		early := make([]byte, n)
		_, _ = io.ReadFull(br, early)
		return &prefixConn{Conn: conn, prefix: early}
	}
	return conn
}

func (e *proxyTestEnv) sendRawProxyRequest(rawReq string) int {
	e.t.Helper()
	conn, err := e.proxyPipeLn.Dial()
	if err != nil {
		e.t.Fatalf("dial proxy pipe: %v", err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, rawReq)
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		e.t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode
}

func createTempSelfSignedCert(t *testing.T, dir, hostOrIP string) (certPath, keyPath string, pool *x509.CertPool) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: hostOrIP},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	if ip := net.ParseIP(hostOrIP); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{hostOrIP}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalPKCS8PrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certPath, keyPath, pool
}
