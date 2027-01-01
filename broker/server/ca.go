package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	caCertFilename      = "ca-cert.pem"
	caKeyFilename       = "ca-key.pem"
	caProfileFilename   = "rayneo-mitm-ca.mobileconfig"
	caValidityDuration  = 10 * 365 * 24 * time.Hour
	leafValidityDays    = 180 // Well under Apple's 398-day HT210176 limit
	leafRenewBeforeLeft = 7 * 24 * time.Hour
)

type cachedLeaf struct {
	cert      *tls.Certificate
	expiresAt time.Time
}

// CertAuthority manages a local Root CA and dynamically mints Apple-HT210176-compliant
// leaf certificates strictly for allowlisted RayNeo API hostnames.
type CertAuthority struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte

	caDir       string
	certPath    string
	keyPath     string
	profilePath string

	mu     sync.RWMutex
	leaves map[string]cachedLeaf
	now    func() time.Time
}

// LoadOrCreateCA loads an existing Root CA from caDir or generates a new ECDSA P-256
// Root CA along with an iOS .mobileconfig installation profile.
func LoadOrCreateCA(caDir string) (*CertAuthority, bool, error) {
	caDir = strings.TrimSpace(caDir)
	if caDir == "" {
		return nil, false, errors.New("ca directory is required")
	}
	certPath := filepath.Join(caDir, caCertFilename)
	keyPath := filepath.Join(caDir, caKeyFilename)
	profilePath := filepath.Join(caDir, caProfileFilename)

	_, errCert := os.Stat(certPath)
	_, errKey := os.Stat(keyPath)

	if errCert == nil && errKey == nil {
		ca, err := loadCAFiles(caDir, certPath, keyPath, profilePath)
		if err != nil {
			return nil, false, err
		}
		// Ensure iOS mobileconfig exists alongside existing CA files.
		if _, errProf := os.Stat(profilePath); errors.Is(errProf, os.ErrNotExist) {
			if werr := writeFileAtomic(profilePath, buildIOSMobileConfig(ca.cert), 0o644); werr != nil {
				return nil, false, fmt.Errorf("write mobileconfig: %w", werr)
			}
		}
		return ca, false, nil
	}
	if !errors.Is(errCert, os.ErrNotExist) || !errors.Is(errKey, os.ErrNotExist) {
		return nil, false, fmt.Errorf("incomplete CA state in %s (expected both %s and %s)", caDir, caCertFilename, caKeyFilename)
	}

	ca, err := generateAndSaveCA(caDir, certPath, keyPath, profilePath)
	if err != nil {
		return nil, false, err
	}
	return ca, true, nil
}

func loadCAFiles(caDir, certPath, keyPath, profilePath string) (*CertAuthority, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read CA cert: %w", err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read CA key: %w", err)
	}

	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil {
		return nil, errors.New("decode CA cert PEM failed")
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA cert: %w", err)
	}
	if !cert.IsCA {
		return nil, errors.New("loaded CA certificate does not have IsCA=true")
	}

	keyBlock, _ := pem.Decode(keyPEM)
	if keyBlock == nil {
		return nil, errors.New("decode CA key PEM failed")
	}
	var ecKey *ecdsa.PrivateKey
	if k, err := x509.ParseECPrivateKey(keyBlock.Bytes); err == nil {
		ecKey = k
	} else if pk, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes); err == nil {
		var ok bool
		ecKey, ok = pk.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("CA private key must be ECDSA")
		}
	} else {
		return nil, fmt.Errorf("parse CA private key: %w", err)
	}

	return &CertAuthority{
		cert:        cert,
		key:         ecKey,
		certPEM:     certPEM,
		caDir:       caDir,
		certPath:    certPath,
		keyPath:     keyPath,
		profilePath: profilePath,
		leaves:      make(map[string]cachedLeaf),
		now:         time.Now,
	}, nil
}

func generateAndSaveCA(caDir, certPath, keyPath, profilePath string) (*CertAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal CA public key: %w", err)
	}
	ski := sha256.Sum256(pubDER)

	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "RayNeo Token Sync Local CA",
			Organization: []string{"RayNeo Token Broker"},
		},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.Add(caValidityDuration),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          ski[:20],
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse created CA cert: %w", err)
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal CA private key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	if err := writeFileAtomic(keyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write CA key: %w", err)
	}
	if err := writeFileAtomic(certPath, certPEM, 0o644); err != nil {
		return nil, fmt.Errorf("write CA cert: %w", err)
	}
	if err := writeFileAtomic(profilePath, buildIOSMobileConfig(cert), 0o644); err != nil {
		return nil, fmt.Errorf("write iOS mobileconfig: %w", err)
	}

	return &CertAuthority{
		cert:        cert,
		key:         key,
		certPEM:     certPEM,
		caDir:       caDir,
		certPath:    certPath,
		keyPath:     keyPath,
		profilePath: profilePath,
		leaves:      make(map[string]cachedLeaf),
		now:         time.Now,
	}, nil
}

// CertForHost returns a cached or freshly minted TLS certificate for an
// allowlisted RayNeo API hostname.
func (ca *CertAuthority) CertForHost(host string) (*tls.Certificate, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if !rayNeoAPIHostRe.MatchString(host) {
		return nil, fmt.Errorf("refusing to mint certificate for non-rayneo host %q", host)
	}

	now := ca.now().UTC()
	ca.mu.RLock()
	if entry, ok := ca.leaves[host]; ok && now.Add(leafRenewBeforeLeft).Before(entry.expiresAt) {
		ca.mu.RUnlock()
		return entry.cert, nil
	}
	ca.mu.RUnlock()

	ca.mu.Lock()
	defer ca.mu.Unlock()
	if entry, ok := ca.leaves[host]; ok && now.Add(leafRenewBeforeLeft).Before(entry.expiresAt) {
		return entry.cert, nil
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key: %w", err)
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	pubDER, err := x509.MarshalPKIXPublicKey(&leafKey.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("marshal leaf public key: %w", err)
	}
	ski := sha256.Sum256(pubDER)

	notAfter := now.Add(leafValidityDays * 24 * time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   host,
			Organization: []string{"RayNeo Token Broker"},
		},
		DNSNames:              []string{host},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		SubjectKeyId:          ski[:20],
		AuthorityKeyId:        ca.cert.SubjectKeyId,
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &leafKey.PublicKey, ca.key)
	if err != nil {
		return nil, fmt.Errorf("sign leaf cert for %s: %w", host, err)
	}
	parsedLeaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return nil, fmt.Errorf("parse leaf cert for %s: %w", host, err)
	}

	tlsCert := &tls.Certificate{
		Certificate: [][]byte{leafDER, ca.cert.Raw},
		PrivateKey:  leafKey,
		Leaf:        parsedLeaf,
	}
	ca.leaves[host] = cachedLeaf{cert: tlsCert, expiresAt: notAfter}
	return tlsCert, nil
}

// RootCertPool returns an x509.CertPool containing this CA (useful in tests).
func (ca *CertAuthority) RootCertPool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	return pool
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate serial number: %w", err)
	}
	if serial.Sign() <= 0 {
		serial = big.NewInt(1)
	}
	return serial, nil
}

func deterministicUUID(seed []byte) string {
	h := sha256.Sum256(seed)
	h[6] = (h[6] & 0x0f) | 0x40
	h[8] = (h[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08X-%04X-%04X-%04X-%012X",
		h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// buildIOSMobileConfig generates an Apple .mobileconfig profile wrapping the
// public Root CA certificate for 1-tap installation on iOS.
func buildIOSMobileConfig(cert *x509.Certificate) []byte {
	certUUID := deterministicUUID(append([]byte("cert:"), cert.Raw...))
	profileUUID := deterministicUUID(append([]byte("profile:"), cert.Raw...))
	b64 := base64.StdEncoding.EncodeToString(cert.Raw)

	var wrapped strings.Builder
	for i := 0; i < len(b64); i += 64 {
		end := i + 64
		if end > len(b64) {
			end = len(b64)
		}
		wrapped.WriteString("\t\t\t\t")
		wrapped.WriteString(b64[i:end])
		wrapped.WriteByte('\n')
	}

	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>PayloadContent</key>
	<array>
		<dict>
			<key>PayloadCertificateFileName</key>
			<string>rayneo-mitm-ca.cer</string>
			<key>PayloadContent</key>
			<data>
%s			</data>
			<key>PayloadDescription</key>
			<string>Local Root CA for RayNeo Selective-MITM Token Sync Proxy (only signs xr-api-*.rayneo.{cn,com})</string>
			<key>PayloadDisplayName</key>
			<string>RayNeo Token Sync Local CA</string>
			<key>PayloadIdentifier</key>
			<string>com.rayneo.tokensync.ca.%s</string>
			<key>PayloadType</key>
			<string>com.apple.security.root</string>
			<key>PayloadUUID</key>
			<string>%s</string>
			<key>PayloadVersion</key>
			<integer>1</integer>
		</dict>
	</array>
	<key>PayloadDescription</key>
	<string>Installs the self-hosted RayNeo Selective-MITM Root CA. After installing, enable full trust in Settings -> General -> About -> Certificate Trust Settings.</string>
	<key>PayloadDisplayName</key>
	<string>RayNeo Token Sync Local CA</string>
	<key>PayloadIdentifier</key>
	<string>com.rayneo.tokensync.profile.%s</string>
	<key>PayloadOrganization</key>
	<string>RayNeo Token Broker</string>
	<key>PayloadRemovalDisallowed</key>
	<false/>
	<key>PayloadType</key>
	<string>Configuration</string>
	<key>PayloadUUID</key>
	<string>%s</string>
	<key>PayloadVersion</key>
	<integer>1</integer>
</dict>
</plist>
`, wrapped.String(), certUUID, certUUID, profileUUID, profileUUID)
	return []byte(xml)
}

// reloadableTLSConfig serves outer TLS for the HTTPS proxy listener and reloads
// certificate/key files automatically when their mtime changes (e.g. Let's Encrypt renewal).
type reloadableTLSConfig struct {
	certFile string
	keyFile  string

	mu          sync.RWMutex
	cert        *tls.Certificate
	certModTime time.Time
	keyModTime  time.Time
	lastCheck   time.Time
}

func newReloadableTLSConfig(certFile, keyFile string) (*reloadableTLSConfig, error) {
	r := &reloadableTLSConfig{
		certFile: strings.TrimSpace(certFile),
		keyFile:  strings.TrimSpace(keyFile),
	}
	if err := r.reload(true); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *reloadableTLSConfig) reload(force bool) error {
	now := time.Now()
	if !force {
		r.mu.RLock()
		recent := now.Sub(r.lastCheck) < 30*time.Second
		r.mu.RUnlock()
		if recent {
			return nil
		}
	}

	cInfo, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("stat proxy TLS cert: %w", err)
	}
	kInfo, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("stat proxy TLS key: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastCheck = now
	if !force && r.cert != nil && cInfo.ModTime().Equal(r.certModTime) && kInfo.ModTime().Equal(r.keyModTime) {
		return nil
	}
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("load proxy TLS keypair: %w", err)
	}
	r.cert = &pair
	r.certModTime = cInfo.ModTime()
	r.keyModTime = kInfo.ModTime()
	return nil
}

func (r *reloadableTLSConfig) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	_ = r.reload(false)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cert == nil {
		return nil, errors.New("proxy TLS certificate unavailable")
	}
	return r.cert, nil
}
