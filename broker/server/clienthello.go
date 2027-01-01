package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	tlsRecordTypeHandshake  = 0x16
	tlsHandshakeClientHello = 0x01
	maxTLSRecordLen         = 16384 + 2048
	maxClientHelloBytes     = 32 * 1024
	maxPassthroughEntries   = 256
)

// dheCipherSuites lists finite-field DHE cipher suites offered by OpenSSL 3.x
// default client configs but never by Flutter dart:io (BoringSSL) or Apple URLSession.
var dheCipherSuites = map[uint16]bool{
	0x0032: true, // TLS_DHE_DSS_WITH_AES_128_CBC_SHA
	0x0033: true, // TLS_DHE_RSA_WITH_AES_128_CBC_SHA
	0x0038: true, // TLS_DHE_DSS_WITH_AES_256_CBC_SHA
	0x0039: true, // TLS_DHE_RSA_WITH_AES_256_CBC_SHA
	0x0040: true, // TLS_DHE_DSS_WITH_AES_128_CBC_SHA256
	0x0067: true, // TLS_DHE_RSA_WITH_AES_128_CBC_SHA256
	0x006a: true, // TLS_DHE_DSS_WITH_AES_256_CBC_SHA256
	0x006b: true, // TLS_DHE_RSA_WITH_AES_256_CBC_SHA256
	0x009e: true, // TLS_DHE_RSA_WITH_AES_128_GCM_SHA256
	0x009f: true, // TLS_DHE_RSA_WITH_AES_256_GCM_SHA384
	0x00a2: true, // TLS_DHE_DSS_WITH_AES_128_GCM_SHA256
	0x00a3: true, // TLS_DHE_DSS_WITH_AES_256_GCM_SHA384
	0xccaa: true, // TLS_DHE_RSA_WITH_CHACHA20_POLY1305_SHA256
}

// ClientHelloInfo holds normalized TLS ClientHello attributes parsed from the
// first flight of bytes before TLS termination.
type ClientHelloInfo struct {
	RecordVersion     uint16
	LegacyVersion     uint16
	SNI               string
	CipherSuites      []uint16
	Extensions        []uint16
	SupportedGroups   []uint16
	ECPointFormats    []uint8
	ALPN              []string
	SupportedVersions []uint16
	HasGREASE         bool
	HasDHE            bool
	Fingerprint       string
}

func isGREASE(v uint16) bool {
	return (v&0x0f0f) == 0x0a0a && (v>>8) == (v&0xff)
}

// LooksPinnedOpenSSL returns true when the ClientHello strongly matches a
// statically linked OpenSSL client such as RayNeo's native C++ AIRuntime
// (libconnect_core.so, Boost.Asio + OpenSSL 3.x with 136 hardcoded root CAs).
func (c *ClientHelloInfo) LooksPinnedOpenSSL() (bool, string) {
	if c == nil {
		return false, ""
	}
	if c.HasDHE {
		return true, "heuristic:dhe_cipher_suite"
	}
	if !c.HasGREASE && len(c.ALPN) == 0 && len(c.CipherSuites) >= 26 {
		return true, "heuristic:large_openssl_cipher_list"
	}
	// OpenSSL 3.x default TLS 1.3 cipher order is AES_256_GCM (0x1302),
	// CHACHA20 (0x1303), AES_128_GCM (0x1301). BoringSSL / dart:io / URLSession
	// advertise AES_128_GCM (0x1301) first.
	if !c.HasGREASE && len(c.ALPN) == 0 && len(c.CipherSuites) >= 2 &&
		c.CipherSuites[0] == 0x1302 && c.CipherSuites[1] == 0x1303 {
		return true, "heuristic:openssl_tls13_order"
	}
	return false, ""
}

// computeFingerprint builds a JA4-inspired deterministic hash of the ClientHello.
// Extensions are sorted so clients that permute extension order still map to one
// fingerprint, while cipher suite order is preserved to distinguish OpenSSL vs BoringSSL.
func (c *ClientHelloInfo) computeFingerprint() string {
	var b strings.Builder
	b.WriteString(strconv.FormatUint(uint64(c.LegacyVersion), 16))
	b.WriteByte('|')
	for i, cs := range c.CipherSuites {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(cs), 16))
	}
	b.WriteByte('|')
	sortedExts := append([]uint16(nil), c.Extensions...)
	sort.Slice(sortedExts, func(i, j int) bool { return sortedExts[i] < sortedExts[j] })
	for i, ext := range sortedExts {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(ext), 16))
	}
	b.WriteByte('|')
	for i, g := range c.SupportedGroups {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(g), 16))
	}
	b.WriteByte('|')
	for i, f := range c.ECPointFormats {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(f), 16))
	}
	b.WriteByte('|')
	for i, p := range c.ALPN {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(p)
	}
	b.WriteByte('|')
	for i, sv := range c.SupportedVersions {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(sv), 16))
	}
	b.WriteByte('|')
	if c.HasGREASE {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])[:16]
}

// readClientHello peeks one (or fragmented) TLS ClientHello record from conn and
// returns both the parsed metadata and the exact raw bytes read so the stream
// can always be replayed untouched.
func readClientHello(conn net.Conn, timeout time.Duration) (*ClientHelloInfo, []byte, error) {
	if timeout > 0 {
		_ = conn.SetReadDeadline(time.Now().Add(timeout))
		defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	}

	var raw []byte
	var handshakeBuf []byte
	var recordVer uint16
	expectedHandshakeLen := -1

	for {
		var hdr [5]byte
		n, err := io.ReadFull(conn, hdr[:])
		if n > 0 {
			raw = append(raw, hdr[:n]...)
		}
		if err != nil {
			return nil, raw, fmt.Errorf("read tls record header: %w", err)
		}
		if hdr[0] != tlsRecordTypeHandshake {
			return nil, raw, fmt.Errorf("not a tls handshake record (type=0x%02x)", hdr[0])
		}
		ver := binary.BigEndian.Uint16(hdr[1:3])
		if recordVer == 0 {
			recordVer = ver
		}
		recLen := int(binary.BigEndian.Uint16(hdr[3:5]))
		if recLen == 0 || recLen > maxTLSRecordLen || len(raw)+recLen > maxClientHelloBytes {
			return nil, raw, fmt.Errorf("tls record length out of bounds (%d)", recLen)
		}

		frag := make([]byte, recLen)
		rn, err := io.ReadFull(conn, frag)
		if rn > 0 {
			raw = append(raw, frag[:rn]...)
			handshakeBuf = append(handshakeBuf, frag[:rn]...)
		}
		if err != nil {
			return nil, raw, fmt.Errorf("read tls record payload: %w", err)
		}

		if expectedHandshakeLen < 0 && len(handshakeBuf) >= 4 {
			if handshakeBuf[0] != tlsHandshakeClientHello {
				return nil, raw, fmt.Errorf("not a client_hello handshake (type=0x%02x)", handshakeBuf[0])
			}
			hsLen := int(handshakeBuf[1])<<16 | int(handshakeBuf[2])<<8 | int(handshakeBuf[3])
			if hsLen <= 0 || hsLen+4 > maxClientHelloBytes {
				return nil, raw, fmt.Errorf("client_hello length out of bounds (%d)", hsLen)
			}
			expectedHandshakeLen = hsLen + 4
		}

		if expectedHandshakeLen > 0 && len(handshakeBuf) >= expectedHandshakeLen {
			info, parseErr := parseClientHelloHandshake(handshakeBuf[:expectedHandshakeLen], recordVer)
			return info, raw, parseErr
		}
		if len(raw) >= maxClientHelloBytes {
			return nil, raw, errors.New("client_hello exceeds maximum size")
		}
	}
}

func parseClientHelloHandshake(hs []byte, recordVer uint16) (*ClientHelloInfo, error) {
	if len(hs) < 4 || hs[0] != tlsHandshakeClientHello {
		return nil, errors.New("invalid client_hello handshake")
	}
	hsLen := int(hs[1])<<16 | int(hs[2])<<8 | int(hs[3])
	if len(hs) < 4+hsLen {
		return nil, errors.New("truncated client_hello handshake")
	}
	body := hs[4 : 4+hsLen]
	pos := 0

	// client_version (2) + random (32)
	if len(body) < 34 {
		return nil, errors.New("truncated client_hello header")
	}
	info := &ClientHelloInfo{
		RecordVersion: recordVer,
		LegacyVersion: binary.BigEndian.Uint16(body[0:2]),
	}
	pos = 34

	// session_id
	if pos+1 > len(body) {
		return nil, errors.New("truncated session_id length")
	}
	sessLen := int(body[pos])
	pos++
	if pos+sessLen > len(body) {
		return nil, errors.New("truncated session_id")
	}
	pos += sessLen

	// cipher_suites
	if pos+2 > len(body) {
		return nil, errors.New("truncated cipher_suites length")
	}
	csLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
	pos += 2
	if csLen < 2 || csLen%2 != 0 || pos+csLen > len(body) {
		return nil, errors.New("invalid cipher_suites")
	}
	info.CipherSuites = make([]uint16, 0, csLen/2)
	for end := pos + csLen; pos < end; pos += 2 {
		cs := binary.BigEndian.Uint16(body[pos : pos+2])
		if isGREASE(cs) {
			info.HasGREASE = true
			continue
		}
		if dheCipherSuites[cs] {
			info.HasDHE = true
		}
		info.CipherSuites = append(info.CipherSuites, cs)
	}

	// compression_methods
	if pos+1 > len(body) {
		return nil, errors.New("truncated compression_methods length")
	}
	compLen := int(body[pos])
	pos++
	if pos+compLen > len(body) {
		return nil, errors.New("truncated compression_methods")
	}
	pos += compLen

	// extensions (optional)
	if pos+2 <= len(body) {
		extTotalLen := int(binary.BigEndian.Uint16(body[pos : pos+2]))
		pos += 2
		if pos+extTotalLen > len(body) {
			return nil, errors.New("truncated extensions")
		}
		extEnd := pos + extTotalLen
		for pos+4 <= extEnd {
			extType := binary.BigEndian.Uint16(body[pos : pos+2])
			extLen := int(binary.BigEndian.Uint16(body[pos+2 : pos+4]))
			pos += 4
			if pos+extLen > extEnd {
				return nil, errors.New("truncated extension payload")
			}
			extData := body[pos : pos+extLen]
			pos += extLen

			if isGREASE(extType) {
				info.HasGREASE = true
				continue
			}
			info.Extensions = append(info.Extensions, extType)

			switch extType {
			case 0x0000: // server_name (SNI)
				if sni := parseSNIExtension(extData); sni != "" {
					info.SNI = sni
				}
			case 0x000a: // supported_groups
				if len(extData) >= 2 {
					gLen := int(binary.BigEndian.Uint16(extData[0:2]))
					if 2+gLen <= len(extData) && gLen%2 == 0 {
						for i := 2; i < 2+gLen; i += 2 {
							g := binary.BigEndian.Uint16(extData[i : i+2])
							if isGREASE(g) {
								info.HasGREASE = true
								continue
							}
							info.SupportedGroups = append(info.SupportedGroups, g)
						}
					}
				}
			case 0x000b: // ec_point_formats
				if len(extData) >= 1 {
					fLen := int(extData[0])
					if 1+fLen <= len(extData) {
						info.ECPointFormats = append(info.ECPointFormats, extData[1:1+fLen]...)
					}
				}
			case 0x0010: // application_layer_protocol_negotiation (ALPN)
				if len(extData) >= 2 {
					aLen := int(binary.BigEndian.Uint16(extData[0:2]))
					if 2+aLen <= len(extData) {
						for i := 2; i < 2+aLen; {
							pLen := int(extData[i])
							i++
							if pLen == 0 || i+pLen > 2+aLen {
								break
							}
							info.ALPN = append(info.ALPN, string(extData[i:i+pLen]))
							i += pLen
						}
					}
				}
			case 0x002b: // supported_versions
				if len(extData) >= 1 {
					vLen := int(extData[0])
					if 1+vLen <= len(extData) && vLen%2 == 0 {
						for i := 1; i < 1+vLen; i += 2 {
							sv := binary.BigEndian.Uint16(extData[i : i+2])
							if isGREASE(sv) {
								info.HasGREASE = true
								continue
							}
							info.SupportedVersions = append(info.SupportedVersions, sv)
						}
					}
				}
			}
		}
	}

	info.Fingerprint = info.computeFingerprint()
	return info, nil
}

func parseSNIExtension(data []byte) string {
	if len(data) < 2 {
		return ""
	}
	listLen := int(binary.BigEndian.Uint16(data[0:2]))
	if 2+listLen > len(data) {
		return ""
	}
	for i := 2; i+3 <= 2+listLen; {
		nameType := data[i]
		nameLen := int(binary.BigEndian.Uint16(data[i+1 : i+3]))
		i += 3
		if i+nameLen > 2+listLen {
			return ""
		}
		if nameType == 0 && nameLen > 0 {
			return strings.ToLower(strings.TrimSuffix(string(data[i:i+nameLen]), "."))
		}
		i += nameLen
	}
	return ""
}

// prefixConn replays peeked bytes before reading from the underlying net.Conn.
type prefixConn struct {
	net.Conn
	prefix []byte
}

func (p *prefixConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

// PassthroughEntry records an auto-learned ClientHello fingerprint that rejected
// MITM certificates and must always receive raw TCP passthrough.
type PassthroughEntry struct {
	Fingerprint string   `json:"fingerprint"`
	Reason      string   `json:"reason"`
	CipherCount int      `json:"cipher_count"`
	ALPN        []string `json:"alpn,omitempty"`
	FirstSeen   string   `json:"first_seen"`
	LastSeen    string   `json:"last_seen"`
	Hits        int64    `json:"hits"`
}

// FingerprintRegistry tracks auto-learned pinned fingerprints (persisted atomically
// to disk) and verified CA-trusting fingerprints (in-memory).
type FingerprintRegistry struct {
	mu          sync.RWMutex
	filePath    string
	passthrough map[string]*PassthroughEntry
	verified    map[string]time.Time
}

// NewFingerprintRegistry loads any previously learned passthrough fingerprints.
func NewFingerprintRegistry(filePath string) (*FingerprintRegistry, error) {
	reg := &FingerprintRegistry{
		filePath:    strings.TrimSpace(filePath),
		passthrough: make(map[string]*PassthroughEntry),
		verified:    make(map[string]time.Time),
	}
	if reg.filePath != "" {
		if err := reg.loadLocked(); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

func (r *FingerprintRegistry) loadLocked() error {
	data, err := os.ReadFile(r.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read fingerprint registry: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	var entries []PassthroughEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parse fingerprint registry: %w", err)
	}
	for i := range entries {
		e := entries[i]
		if e.Fingerprint == "" {
			continue
		}
		cp := e
		r.passthrough[e.Fingerprint] = &cp
	}
	return nil
}

func (r *FingerprintRegistry) persistLocked() error {
	if r.filePath == "" {
		return nil
	}
	entries := make([]PassthroughEntry, 0, len(r.passthrough))
	for _, e := range r.passthrough {
		entries = append(entries, *e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Fingerprint < entries[j].Fingerprint
	})
	payload, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')
	return writeFileAtomic(r.filePath, payload, 0o600)
}

func (r *FingerprintRegistry) IsPassthrough(fp string) (PassthroughEntry, bool) {
	if fp == "" {
		return PassthroughEntry{}, false
	}
	r.mu.RLock()
	e, ok := r.passthrough[fp]
	if !ok {
		r.mu.RUnlock()
		return PassthroughEntry{}, false
	}
	cp := *e
	r.mu.RUnlock()
	return cp, true
}

func (r *FingerprintRegistry) RecordPassthroughHit(fp string, now time.Time) {
	if fp == "" {
		return
	}
	r.mu.Lock()
	if e, ok := r.passthrough[fp]; ok {
		e.Hits++
		e.LastSeen = formatUTCSeconds(now)
	}
	r.mu.Unlock()
}

func (r *FingerprintRegistry) IsVerified(fp string) bool {
	if fp == "" {
		return false
	}
	r.mu.RLock()
	_, ok := r.verified[fp]
	r.mu.RUnlock()
	return ok
}

func (r *FingerprintRegistry) MarkVerified(fp string, now time.Time) {
	if fp == "" {
		return
	}
	r.mu.Lock()
	r.verified[fp] = now.UTC()
	r.mu.Unlock()
}

// MarkPassthrough permanently adds a ClientHello fingerprint to the passthrough
// list and persists it atomically. Returns true if the entry was newly learned.
func (r *FingerprintRegistry) MarkPassthrough(info *ClientHelloInfo, reason string, now time.Time) (bool, error) {
	if info == nil || info.Fingerprint == "" {
		return false, nil
	}
	ts := formatUTCSeconds(now)
	r.mu.Lock()
	defer r.mu.Unlock()

	if existing, ok := r.passthrough[info.Fingerprint]; ok {
		existing.Hits++
		existing.LastSeen = ts
		return false, nil
	}
	if len(r.passthrough) >= maxPassthroughEntries {
		// Evict oldest entry by LastSeen to keep state bounded.
		var oldestKey, oldestTime string
		for k, v := range r.passthrough {
			if oldestKey == "" || v.LastSeen < oldestTime {
				oldestKey = k
				oldestTime = v.LastSeen
			}
		}
		if oldestKey != "" {
			delete(r.passthrough, oldestKey)
		}
	}
	delete(r.verified, info.Fingerprint)
	r.passthrough[info.Fingerprint] = &PassthroughEntry{
		Fingerprint: info.Fingerprint,
		Reason:      reason,
		CipherCount: len(info.CipherSuites),
		ALPN:        append([]string(nil), info.ALPN...),
		FirstSeen:   ts,
		LastSeen:    ts,
		Hits:        1,
	}
	return true, r.persistLocked()
}

func (r *FingerprintRegistry) Snapshot() (passthrough []PassthroughEntry, verifiedCount int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	passthrough = make([]PassthroughEntry, 0, len(r.passthrough))
	for _, e := range r.passthrough {
		cp := *e
		cp.ALPN = append([]string(nil), e.ALPN...)
		passthrough = append(passthrough, cp)
	}
	sort.Slice(passthrough, func(i, j int) bool {
		return passthrough[i].Fingerprint < passthrough[j].Fingerprint
	})
	return passthrough, len(r.verified)
}

// isCertRejectionError reports whether err indicates the TLS client rejected
// our MITM server certificate (e.g. pinned OpenSSL sending unknown_ca or bad_certificate).
func isCertRejectionError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown certificate authority") ||
		strings.Contains(msg, "bad certificate") ||
		strings.Contains(msg, "certificate unknown") ||
		strings.Contains(msg, "unsupported certificate") ||
		strings.Contains(msg, "certificate expired") ||
		strings.Contains(msg, "certificate revoked") ||
		strings.Contains(msg, "decrypt error")
}

func writeFileAtomic(path string, payload []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".rayneo-broker-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(payload); err != nil {
		cleanup()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}
