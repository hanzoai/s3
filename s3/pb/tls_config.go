package pb

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"

	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/util"
)

// DialOption is the grpc-free client dial option threaded through the s3 RPC
// stack. The real dialing is the ZAP transport (transport.Dial/DialTLS with the
// PQ X-Wing curve), so the only thing a dial needs from configuration is the
// optional client *tls.Config — TLS is nil for plaintext (loopback / dev).
// LoadClientTLS builds it; the volume/broker grpc fallback and the ZAP dials
// consume TLS.
type DialOption struct {
	TLS *tls.Config
}

// --- raw *tls.Config for the native ZAP transport (PQ-TLS) ---
// ServerTLSConfig/ClientTLSConfig and MustPQServerTLSConfig/MustPQClientTLSConfig
// build a *tls.Config from <component>.cert/.key + grpc.ca +
// <component>.allowed_commonNames and ALWAYS wrap non-nil configs with
// transport.PQTLSConfig (TLS 1.3 preferring MLKEM1024 with X25519MLKEM768
// fallback, zero NIST P-curves) or transport.PurePQTLSConfig (TLS 1.3 +
// MLKEM1024 + FIPS 204 ML-DSA certificates only) when PurePQ() is enabled.
// When RequirePQ() or PurePQ() is true, missing certs fail closed with
// transport.ErrPQRequired / transport.ErrPurePQRequired.

func parseEnvBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// PurePQ reports whether 100% Pure Post-Quantum ZAP (TLS 1.3 + MLKEM1024 +
// FIPS 204 ML-DSA certificates, zero P-256/RSA/ECDSA/Ed25519/X25519) is
// enabled via HANZO_ZAP_PURE_PQ ("1"/"true"/"yes") or the viper key
// "zap.pure_pq".
func PurePQ() bool {
	if parseEnvBool(os.Getenv("HANZO_ZAP_PURE_PQ")) {
		return true
	}
	return util.GetViper().GetBool("zap.pure_pq")
}

func purePQForConfig(config *util.ViperProxy) bool {
	if PurePQ() {
		return true
	}
	return config != nil && config.GetBool("zap.pure_pq")
}

// RequirePQ reports whether strict Post-Quantum ZAP (TLS 1.3 + MLKEM1024 /
// X25519MLKEM768, fail-closed with no plaintext fallback) is enabled via
// HANZO_ZAP_REQUIRE_PQ / HANZO_ZAP_PURE_PQ ("1"/"true"/"yes") or the viper
// keys "zap.require_pq" / "zap.pure_pq".
func RequirePQ() bool {
	if PurePQ() {
		return true
	}
	if parseEnvBool(os.Getenv("HANZO_ZAP_REQUIRE_PQ")) {
		return true
	}
	return util.GetViper().GetBool("zap.require_pq")
}

func requirePQForConfig(config *util.ViperProxy) bool {
	if RequirePQ() {
		return true
	}
	return config != nil && (config.GetBool("zap.require_pq") || config.GetBool("zap.pure_pq"))
}

func pqErrForMode(pure bool) error {
	if pure {
		return transport.ErrPurePQRequired
	}
	return transport.ErrPQRequired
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
		if !transport.IsPQCert(parsed) {
			return fmt.Errorf("%w: %s certificate[%d] uses %v/%v, want FIPS 204 ML-DSA",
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
	if !pool.AppendCertsFromPEM(data) {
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

// MustPQServerTLSConfig returns a PQ-pinned server *tls.Config (mTLS via
// transport.PQTLSConfig, or transport.PurePQTLSConfig when PurePQ() /
// "zap.pure_pq" is active) for the ZAP transport.
// When RequirePQ() or PurePQ() is true and certs are missing, invalid, or
// non-ML-DSA (in pure PQ mode), it fails closed returning an error wrapping
// transport.ErrPQRequired (and transport.ErrPurePQRequired in pure PQ mode).
// When PQ is not required and <component>.cert/.key are unset, it returns (nil, nil).
func MustPQServerTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	pure := purePQForConfig(config)
	strict := requirePQForConfig(config) || pure
	pqErr := pqErrForMode(pure)
	if config == nil {
		if strict {
			return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", pqErr, component)
		}
		return nil, nil
	}
	certFile, keyFile := config.GetString(component+".cert"), config.GetString(component+".key")
	if certFile == "" || keyFile == "" {
		if strict {
			return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", pqErr, component)
		}
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): load keypair: %v", pqErr, component, err)
	}
	if pure {
		if err := validatePurePQCert(cert, component); err != nil {
			return nil, err
		}
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	caFile := config.GetString("grpc.ca")
	if caFile == "" {
		// Fail closed: a mesh component with a server cert but no client CA would
		// present a cert and accept ANY client (one-way TLS, no mutual auth) — a
		// silent mTLS downgrade. Internal ZAP services are mTLS-only; refuse to
		// serve rather than silently drop client authentication.
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): %s.cert/.key set but grpc.ca is empty — refusing to serve one-way TLS on the internal mesh; set grpc.ca for mutual PQ-TLS", pqErr, component, component)
	}
	pool, err := certPoolFromFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): grpc.ca %q unreadable: %v — refusing to serve without client-cert verification", pqErr, component, caFile, err)
	}
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	applyCommonNameVerification(cfg, config, component)
	if pure {
		return transport.PurePQTLSConfig(cfg), nil
	}
	return transport.PQTLSConfig(cfg), nil
}

// MustPQClientTLSConfig returns a PQ-pinned client *tls.Config (via
// transport.PQTLSConfig, or transport.PurePQTLSConfig when PurePQ() /
// "zap.pure_pq" is active) for the ZAP transport.
// When RequirePQ() or PurePQ() is true and certs are missing, invalid, or
// non-ML-DSA (in pure PQ mode), it fails closed returning an error wrapping
// transport.ErrPQRequired (and transport.ErrPurePQRequired in pure PQ mode).
// When PQ is not required and <component>.cert/.key are unset, it returns (nil, nil).
func MustPQClientTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	pure := purePQForConfig(config)
	strict := requirePQForConfig(config) || pure
	pqErr := pqErrForMode(pure)
	if config == nil {
		if strict {
			return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", pqErr, component)
		}
		return nil, nil
	}
	certFile, keyFile := config.GetString(component+".cert"), config.GetString(component+".key")
	if certFile == "" || keyFile == "" {
		if strict {
			return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", pqErr, component)
		}
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ClientTLSConfig(%s): load keypair: %v", pqErr, component, err)
	}
	if pure {
		if err := validatePurePQCert(cert, component); err != nil {
			return nil, err
		}
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	if caFile := config.GetString("grpc.ca"); caFile != "" {
		pool, err := certPoolFromFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("%w: ClientTLSConfig(%s): ca: %v", pqErr, component, err)
		}
		cfg.RootCAs = pool
	}
	if pure {
		return transport.PurePQTLSConfig(cfg), nil
	}
	return transport.PQTLSConfig(cfg), nil
}

// ServerTLSConfig returns a PQ-pinned server *tls.Config (mTLS:
// RequireAndVerifyClientCert + CN gate + transport.PQTLSConfig) for the ZAP
// transport, or nil if <component>.cert/.key is unset and PQ is not required.
// Fails closed via glog.Fatalf if RequirePQ() is active or if cert/key are set
// without a valid grpc.ca.
func ServerTLSConfig(config *util.ViperProxy, component string) *tls.Config {
	cfg, err := MustPQServerTLSConfig(config, component)
	if err != nil {
		if requirePQForConfig(config) || strings.Contains(err.Error(), "grpc.ca") {
			glog.Fatalf("%v", err)
		}
		glog.Warningf("%v", err)
		return nil
	}
	return cfg
}

// ClientTLSConfig returns a PQ-pinned client *tls.Config (presents <component>
// cert, trusts grpc.ca, pinned via transport.PQTLSConfig) for the ZAP transport,
// or nil if <component>.cert/.key is unset and PQ is not required.
func ClientTLSConfig(config *util.ViperProxy, component string) *tls.Config {
	cfg, err := MustPQClientTLSConfig(config, component)
	if err != nil {
		if requirePQForConfig(config) {
			glog.Fatalf("%v", err)
		}
		glog.Warningf("%v", err)
		return nil
	}
	return cfg
}

// DialZap dials a ZAP endpoint for component. When TLS certs are configured,
// it dials via transport.DialPurePQ (when PurePQ() is active: TLS 1.3 +
// MLKEM1024 + ML-DSA certs) or transport.DialTLS (TLS 1.3 + MLKEM1024 /
// X25519MLKEM768) and verifies the negotiated handshake state. When RequirePQ()
// or PurePQ() is active and certs are missing or invalid, it fails closed.
func DialZap(addr, component string) (transport.Conn, error) {
	pure := PurePQ()
	cfg, err := MustPQClientTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
		if pure {
			conn, err := transport.DialPurePQ("tcp", addr, cfg)
			if err != nil {
				return nil, err
			}
			if err := transport.VerifyPurePQTLSState(conn.TLS()); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		}
		conn, err := transport.DialTLS("tcp", addr, cfg)
		if err != nil {
			return nil, err
		}
		if err := transport.VerifyPQTLSState(conn.TLS()); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return transport.Dial("tcp", addr)
}

// ListenStreamZap starts a streaming+unary ZAP listener for component. When
// certs are configured, it serves Pure-PQ mTLS (MLKEM1024 + ML-DSA via
// transport.ListenStreamPurePQ) if PurePQ() is active, or PQ mTLS (MLKEM1024 /
// X25519MLKEM768 via transport.ListenStreamTLS) otherwise. When RequirePQ() or
// PurePQ() is active and certs are missing or invalid, it fails closed.
func ListenStreamZap(addr, component string, dispatch transport.Dispatch, stream transport.StreamHandler) (srv *transport.Server, pqTLS bool, err error) {
	pure := PurePQ()
	tlsCfg, err := MustPQServerTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, false, err
	}
	if tlsCfg != nil {
		if pure {
			srv, err = transport.ListenStreamPurePQ("tcp", addr, tlsCfg, dispatch, stream)
			return srv, true, err
		}
		srv, err = transport.ListenStreamTLS("tcp", addr, tlsCfg, dispatch, stream)
		return srv, true, err
	}
	srv, err = transport.ListenStream("tcp", addr, dispatch, stream)
	return srv, false, err
}

// VerifyZapConnPQ verifies that a ZAP connection satisfies PQ TLS requirements:
//   - When PurePQ() is true, transport.VerifyPurePQTLSState must succeed
//     (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA certificates).
//   - Otherwise, whenever conn carries TLS or RequirePQ() is true,
//     transport.VerifyPQTLSState must succeed (TLS 1.3 + MLKEM1024 or
//     X25519MLKEM768).
// Plaintext connections are permitted only when RequirePQ() and PurePQ() are
// false and conn.TLS() == nil.
func VerifyZapConnPQ(conn transport.Conn) error {
	pure := PurePQ()
	if conn == nil {
		return fmt.Errorf("%w: nil ZAP connection", pqErrForMode(pure))
	}
	st := conn.TLS()
	if pure {
		if err := transport.VerifyPurePQTLSState(st); err != nil {
			if errors.Is(err, transport.ErrPurePQRequired) {
				return err
			}
			return fmt.Errorf("%w: %v", transport.ErrPurePQRequired, err)
		}
		return nil
	}
	if st != nil || RequirePQ() {
		if err := transport.VerifyPQTLSState(st); err != nil {
			if errors.Is(err, transport.ErrPQRequired) {
				return err
			}
			return fmt.Errorf("%w: %v", transport.ErrPQRequired, err)
		}
	}
	return nil
}
