package pb

import (
	"bytes"
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/util"
)

// DialOption is the client dial option threaded through the s3 RPC stack.
// LoadClientTLS builds an unconditional Pure-PQ mTLS 1.3 *tls.Config
// (MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA) consumed by ZAP dials.
type DialOption struct {
	TLS *tls.Config
}

const (
	// DefaultPQTLSPath is the canonical fleet Pure-PQ mTLS 1.3 bundle directory
	// ({ca.crt,tls.crt,tls.key}), matching hanzoai/sql and hanzoai/datastore.
	DefaultPQTLSPath = "/etc/hanzo/pq-zap-tls"
	// DefaultPQTLSServerName is the canonical SAN of the fleet PQ-TLS bundle.
	DefaultPQTLSServerName = "hanzo-pq-zap.internal"
)

var defaultPQTLSPath = DefaultPQTLSPath

func tlsBundleExists(dir string) bool {
	if strings.TrimSpace(dir) == "" {
		return false
	}
	for _, name := range []string{"tls.crt", "tls.key", "ca.crt"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

// DefaultPQTLSBundleDir returns the Pure-PQ mTLS 1.3 bundle directory used
// when security.toml does not set explicit cert/key/CA paths: HANZO_PQ_TLS_DIR
// when non-empty, otherwise DefaultPQTLSPath (/etc/hanzo/pq-zap-tls).
func DefaultPQTLSBundleDir() string {
	if dir := strings.TrimSpace(os.Getenv("HANZO_PQ_TLS_DIR")); dir != "" {
		return dir
	}
	return defaultPQTLSPath
}

// PQTLSBundleAt returns the Pure-PQ mTLS 1.3 cert, key, and CA paths inside dir
// when all three regular files (tls.crt, tls.key, ca.crt) exist on disk.
func PQTLSBundleAt(dir string) (certFile, keyFile, caFile string, ok bool) {
	if !tlsBundleExists(dir) {
		return "", "", "", false
	}
	return filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt"), true
}

func resolvePQTLSCertPaths(config *util.ViperProxy, component, defaultDir string) (certFile, keyFile, caFile string, autoLoaded bool) {
	certFile = strings.TrimSpace(config.GetString(component + ".cert"))
	keyFile = strings.TrimSpace(config.GetString(component + ".key"))
	caFile = strings.TrimSpace(config.GetString("grpc.ca"))
	if certFile == "" && keyFile == "" && caFile == "" {
		if c, k, ca, ok := PQTLSBundleAt(defaultDir); ok {
			return c, k, ca, true
		}
	}
	return certFile, keyFile, caFile, false
}

// --- raw *tls.Config for the native ZAP transport (Pure-PQ mTLS 1.3) ---
// ServerTLSConfig/ClientTLSConfig and MustPQServerTLSConfig/MustPQClientTLSConfig
// unconditionally build a strict Pure-PQ mTLS 1.3 *tls.Config (TLS 1.3 +
// MLKEM1024 + FIPS 204 ML-DSA-65 leaf + ML-DSA-65/87 CA + mTLS) from
// <component>.cert/.key + grpc.ca + <component>.allowed_commonNames.
// Missing or non-ML-DSA-65 certs always fail closed with transport.ErrPurePQRequired.

func fleetCertAllowed(cert *x509.Certificate, ca bool) bool {
	if cert == nil || cert.IsCA != ca || (cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87) {
		return false
	}
	key, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && key != nil && (key.Parameters() == mldsa.MLDSA65() || (ca && key.Parameters() == mldsa.MLDSA87()))
}

func verifyFleetPeer(state tls.ConnectionState) error {
	if state.DidResume || len(state.VerifiedChains) == 0 || len(state.PeerCertificates) == 0 {
		return fmt.Errorf("%w: fresh verified peer identity required", transport.ErrPurePQRequired)
	}
	check := func(chain []*x509.Certificate) error {
		if len(chain) == 0 {
			return fmt.Errorf("%w: empty certificate chain", transport.ErrPurePQRequired)
		}
		for i, cert := range chain {
			if !fleetCertAllowed(cert, i > 0) {
				return fmt.Errorf("%w: expected ML-DSA-65 workload and ML-DSA-65/87 issuers", transport.ErrPurePQRequired)
			}
		}
		return nil
	}
	for _, chain := range state.VerifiedChains {
		if err := check(chain); err != nil {
			return err
		}
	}
	return check(state.PeerCertificates)
}

// pureServiceConfig unconditionally pins TLS 1.3, pure ML-KEM-1024, ML-DSA-65
// workload / ML-DSA-65/87 CA peer verification, and disables session tickets.
func pureServiceConfig(cfg *tls.Config) *tls.Config {
	cfg.MinVersion = tls.VersionTLS13
	cfg.MaxVersion = tls.VersionTLS13
	cfg.SessionTicketsDisabled = true
	cfg.InsecureSkipVerify = false
	prevVerify := cfg.VerifyConnection
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if err := verifyFleetPeer(state); err != nil {
			return err
		}
		if prevVerify != nil {
			return prevVerify(state)
		}
		return nil
	}
	return transport.PurePQTLSConfig(cfg)
}

// PurePQ reports whether 100% Pure Post-Quantum mTLS 1.3 ZAP (MLKEM1024 +
// FIPS 204 ML-DSA-65, zero hybrid/classical/plaintext fallback) is enabled.
// Always true.
func PurePQ() bool {
	return true
}

func purePQForConfig(_ *util.ViperProxy) bool {
	return true
}

// RequirePQ reports whether strict Post-Quantum mTLS 1.3 ZAP (fail-closed with
// zero plaintext fallback) is enabled. Always true.
func RequirePQ() bool {
	return true
}

func requirePQForConfig(_ *util.ViperProxy) bool {
	return true
}

func pqErrForMode(_ bool) error {
	return transport.ErrPurePQRequired
}

func validatePurePQCert(cert tls.Certificate, component string) error {
	if len(cert.Certificate) == 0 {
		return fmt.Errorf("%w: %s missing certificate chain", transport.ErrPurePQRequired, component)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return fmt.Errorf("%w: %s parse certificate[%d]: %v", transport.ErrPurePQRequired, component, i, err)
		}
		if !fleetCertAllowed(parsed, i > 0) {
			return fmt.Errorf("%w: %s certificate[%d] uses %v/%v, want ML-DSA-65 workload and ML-DSA-65/87 issuers",
				transport.ErrPurePQRequired, component, i, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
		}
	}
	return nil
}

func certPoolFromFile(caFile string) (*x509.CertPool, error) {
	data, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	rest := data
	found := 0
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		parsed, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: parse CA cert[%d] in %s: %v", transport.ErrPurePQRequired, found, caFile, err)
		}
		if !fleetCertAllowed(parsed, true) {
			return nil, fmt.Errorf("%w: CA cert[%d] in %s uses %v/%v, want FIPS 204 ML-DSA-65/87 CA",
				transport.ErrPurePQRequired, found, caFile, parsed.PublicKeyAlgorithm, parsed.SignatureAlgorithm)
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("no certificates parsed from %s", caFile)
	}
	return pool, nil
}

// applyCommonNameVerification gates the peer leaf cert's CommonName against
// <component>.allowed_commonNames / grpc.allowed_wildcard_domain.
func applyCommonNameVerification(cfg *tls.Config, config *util.ViperProxy, component string) {
	allowedCN := config.GetString(component + ".allowed_commonNames")
	allowedWildcard := config.GetString("grpc.allowed_wildcard_domain")
	if allowedCN == "" && allowedWildcard == "" {
		return
	}
	allowed := make(map[string]bool)
	for _, s := range strings.Split(allowedCN, ",") {
		if s != "" {
			allowed[s] = true
		}
	}
	cfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
		if len(rawCerts) == 0 {
			return fmt.Errorf("no peer certificate presented")
		}
		leaf, err := x509.ParseCertificate(rawCerts[0])
		if err != nil {
			return err
		}
		cn := leaf.Subject.CommonName
		if allowedWildcard != "" && strings.HasSuffix(cn, allowedWildcard) {
			return nil
		}
		if allowed[cn] {
			return nil
		}
		return fmt.Errorf("invalid peer common name: %s", cn)
	}
}

// MustPQServerTLSConfig unconditionally returns a strict Pure-PQ mTLS 1.3
// server *tls.Config (MLKEM1024 + ML-DSA-65 leaf + ML-DSA-65/87 CA +
// RequireAndVerifyClientCert). When <component>.cert/.key and grpc.ca are all
// unset, it falls back to HANZO_PQ_TLS_DIR (when set) or the canonical fleet
// bundle at /etc/hanzo/pq-zap-tls/ ({ca.crt,tls.crt,tls.key}) if present on
// disk. Fails closed with transport.ErrPurePQRequired if certs/CA are missing,
// unreadable, or non-ML-DSA-65.
func MustPQServerTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	return mustPQServerTLSConfig(config, component, DefaultPQTLSBundleDir())
}

func mustPQServerTLSConfig(config *util.ViperProxy, component, defaultDir string) (*tls.Config, error) {
	if config == nil {
		return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", transport.ErrPurePQRequired, component)
	}
	certFile, keyFile, caFile, _ := resolvePQTLSCertPaths(config, component, defaultDir)
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", transport.ErrPurePQRequired, component)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): load keypair: %v", transport.ErrPurePQRequired, component, err)
	}
	if err := validatePurePQCert(cert, component); err != nil {
		return nil, err
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	if caFile == "" {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): %s.cert/.key set but grpc.ca is empty — refusing to serve one-way TLS on the internal mesh; set grpc.ca for mutual Pure-PQ TLS", transport.ErrPurePQRequired, component, component)
	}
	pool, err := certPoolFromFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): grpc.ca %q invalid: %v — refusing to serve without ML-DSA-65/87 client-cert verification", transport.ErrPurePQRequired, component, caFile, err)
	}
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	applyCommonNameVerification(cfg, config, component)
	return pureServiceConfig(cfg), nil
}

// MustPQClientTLSConfig unconditionally returns a strict Pure-PQ mTLS 1.3
// client *tls.Config (MLKEM1024 + ML-DSA-65 leaf + ML-DSA-65/87 CA). When
// <component>.cert/.key and grpc.ca are all unset, it falls back to
// HANZO_PQ_TLS_DIR (when set) or the canonical fleet bundle at
// /etc/hanzo/pq-zap-tls/{ca.crt,tls.crt,tls.key} if present on disk (defaulting
// ServerName to hanzo-pq-zap.internal unless overridden via grpc.server_name or
// HANZO_ZAP_TLS_SERVER_NAME). Fails closed with transport.ErrPurePQRequired if
// certs/CA are missing, unreadable, or non-ML-DSA-65.
func MustPQClientTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	return mustPQClientTLSConfig(config, component, DefaultPQTLSBundleDir())
}

func mustPQClientTLSConfig(config *util.ViperProxy, component, defaultDir string) (*tls.Config, error) {
	if config == nil {
		return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", transport.ErrPurePQRequired, component)
	}
	certFile, keyFile, caFile, autoLoaded := resolvePQTLSCertPaths(config, component, defaultDir)
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", transport.ErrPurePQRequired, component)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ClientTLSConfig(%s): load keypair: %v", transport.ErrPurePQRequired, component, err)
	}
	if err := validatePurePQCert(cert, component); err != nil {
		return nil, err
	}
	if caFile == "" {
		return nil, fmt.Errorf("%w: %s client requires grpc.ca for Pure-PQ mTLS 1.3", transport.ErrPurePQRequired, component)
	}
	pool, err := certPoolFromFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ClientTLSConfig(%s): ca: %v", transport.ErrPurePQRequired, component, err)
	}
	cfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      pool,
		MinVersion:   tls.VersionTLS13,
	}
	if sn := strings.TrimSpace(config.GetString("grpc.server_name")); sn != "" {
		cfg.ServerName = sn
	} else if sn := strings.TrimSpace(os.Getenv("HANZO_ZAP_TLS_SERVER_NAME")); sn != "" {
		cfg.ServerName = sn
	} else if autoLoaded {
		cfg.ServerName = DefaultPQTLSServerName
	}
	return pureServiceConfig(cfg), nil
}

// ServerTLSConfig returns an unconditional Pure-PQ mTLS 1.3 server *tls.Config.
// Fails closed via glog.Fatalf if certs/CA are missing or non-ML-DSA-65.
func ServerTLSConfig(config *util.ViperProxy, component string) *tls.Config {
	cfg, err := MustPQServerTLSConfig(config, component)
	if err != nil {
		glog.Fatalf("%v", err)
	}
	return cfg
}

// ClientTLSConfig returns an unconditional Pure-PQ mTLS 1.3 client *tls.Config.
// Fails closed via glog.Fatalf if certs/CA are missing or non-ML-DSA-65.
func ClientTLSConfig(config *util.ViperProxy, component string) *tls.Config {
	cfg, err := MustPQClientTLSConfig(config, component)
	if err != nil {
		glog.Fatalf("%v", err)
	}
	return cfg
}

// DialZap unconditionally dials a ZAP endpoint over strict Pure-PQ mTLS 1.3
// (TLS 1.3 + MLKEM1024 + ML-DSA-65 leaf / ML-DSA-65/87 CA) and verifies the
// negotiated handshake state fail-closed. Zero hybrid or plaintext fallback.
func DialZap(addr, component string) (transport.Conn, error) {
	cfg, err := MustPQClientTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, err
	}
	return dialZapPurePQ(addr, cfg)
}

// DialZapWithTLS unconditionally dials a ZAP endpoint using an explicit
// *tls.Config, enforcing strict Pure-PQ mTLS 1.3 (TLS 1.3 + MLKEM1024 +
// FIPS 204 ML-DSA-65 workload / ML-DSA-65/87 CA + fresh verified mutual auth).
// Fails closed with transport.ErrPurePQRequired if cfg is nil, lacks ML-DSA-65
// client credentials or RootCAs, or fails post-handshake verification.
func DialZapWithTLS(addr string, cfg *tls.Config) (transport.Conn, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil TLS config (fail-closed)", transport.ErrPurePQRequired)
	}
	if len(cfg.Certificates) == 0 && cfg.GetClientCertificate == nil {
		return nil, fmt.Errorf("%w: client certificate required for Pure-PQ mTLS 1.3", transport.ErrPurePQRequired)
	}
	for _, cert := range cfg.Certificates {
		if err := validatePurePQCert(cert, "dial"); err != nil {
			return nil, err
		}
	}
	if cfg.RootCAs == nil {
		return nil, fmt.Errorf("%w: RootCAs required for Pure-PQ mTLS 1.3", transport.ErrPurePQRequired)
	}
	return dialZapPurePQ(addr, pureServiceConfig(cfg.Clone()))
}

// DialZapWithOption dials addr over strict Pure-PQ mTLS 1.3 ZAP, honoring an
// explicit DialOption.TLS when set (such as per-cluster security.toml configs
// loaded by filer.sync -a.security/-b.security) and otherwise resolving
// credentials from util.GetViper() for component.
func DialZapWithOption(addr, component string, opt DialOption) (transport.Conn, error) {
	if opt.TLS != nil {
		return DialZapWithTLS(addr, opt.TLS)
	}
	return DialZap(addr, component)
}

func dialZapPurePQ(addr string, cfg *tls.Config) (transport.Conn, error) {
	conn, err := dialPurePQ(addr, cfg, zapPeerTimeout)
	if err != nil {
		return nil, err
	}
	if err := VerifyZapConnPQ(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// ListenStreamZap unconditionally starts a streaming+unary ZAP listener over
// strict Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65 via transport.ListenStreamPurePQ).
// Fails closed if certs/CA are missing or non-ML-DSA-65.
func ListenStreamZap(addr, component string, dispatch transport.Dispatch, stream transport.StreamHandler) (srv *transport.Server, pqTLS bool, err error) {
	if dispatch != nil {
		orig := dispatch
		dispatch = func(env []byte) ([]byte, error) {
			return orig(bytes.Clone(env))
		}
	}
	tlsCfg, err := MustPQServerTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, false, err
	}
	srv, err = transport.ListenStreamPurePQ("tcp", addr, tlsCfg, dispatch, stream)
	return srv, err == nil, err
}

// VerifyZapConnPQ unconditionally verifies that conn negotiated strict Pure-PQ
// mTLS 1.3 (TLS 1.3 + MLKEM1024 + ML-DSA-65 workload / ML-DSA-65/87 CA + fresh
// non-resumed mutual authentication).
func VerifyZapConnPQ(conn transport.Conn) error {
	if conn == nil {
		return fmt.Errorf("%w: nil ZAP connection", transport.ErrPurePQRequired)
	}
	st := conn.TLS()
	if err := transport.VerifyPurePQTLSState(st); err != nil {
		if errors.Is(err, transport.ErrPurePQRequired) {
			return err
		}
		return fmt.Errorf("%w: %v", transport.ErrPurePQRequired, err)
	}
	if len(st.LocalCertificate) == 0 {
		return fmt.Errorf("%w: no local certificate presented", transport.ErrPurePQRequired)
	}
	return verifyFleetPeer(*st)
}
