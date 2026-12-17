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
// transport.PQTLSConfig (TLS 1.3 + X25519MLKEM768 + VerifyPQTLSState).
// When RequirePQ() is true, missing certs fail closed with transport.ErrPQRequired.

func parseEnvBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// RequirePQ reports whether strict Post-Quantum ZAP (TLS 1.3 + X25519MLKEM768,
// fail-closed with no plaintext fallback) is enabled via HANZO_ZAP_REQUIRE_PQ
// ("1"/"true"/"yes") or the viper key "zap.require_pq".
func RequirePQ() bool {
	if parseEnvBool(os.Getenv("HANZO_ZAP_REQUIRE_PQ")) {
		return true
	}
	return util.GetViper().GetBool("zap.require_pq")
}

func requirePQForConfig(config *util.ViperProxy) bool {
	if RequirePQ() {
		return true
	}
	return config != nil && config.GetBool("zap.require_pq")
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

// MustPQServerTLSConfig returns a PQ-pinned server *tls.Config (TLS 1.3 +
// X25519MLKEM768 mTLS via transport.PQTLSConfig) for the ZAP transport.
// When RequirePQ() (or config "zap.require_pq") is true and certs are missing
// or invalid, it fails closed returning an error wrapping transport.ErrPQRequired.
// When PQ is not required and <component>.cert/.key are unset, it returns (nil, nil).
func MustPQServerTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	strict := requirePQForConfig(config)
	if config == nil {
		if strict {
			return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", transport.ErrPQRequired, component)
		}
		return nil, nil
	}
	certFile, keyFile := config.GetString(component+".cert"), config.GetString(component+".key")
	if certFile == "" || keyFile == "" {
		if strict {
			return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", transport.ErrPQRequired, component)
		}
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): load keypair: %v", transport.ErrPQRequired, component, err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	caFile := config.GetString("grpc.ca")
	if caFile == "" {
		// Fail closed: a mesh component with a server cert but no client CA would
		// present a cert and accept ANY client (one-way TLS, no mutual auth) — a
		// silent mTLS downgrade. Internal ZAP services are mTLS-only; refuse to
		// serve rather than silently drop client authentication.
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): %s.cert/.key set but grpc.ca is empty — refusing to serve one-way TLS on the internal mesh; set grpc.ca for mutual PQ-TLS", transport.ErrPQRequired, component, component)
	}
	pool, err := certPoolFromFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ServerTLSConfig(%s): grpc.ca %q unreadable: %v — refusing to serve without client-cert verification", transport.ErrPQRequired, component, caFile, err)
	}
	cfg.ClientCAs = pool
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	applyCommonNameVerification(cfg, config, component)
	return transport.PQTLSConfig(cfg), nil
}

// MustPQClientTLSConfig returns a PQ-pinned client *tls.Config (TLS 1.3 +
// X25519MLKEM768 via transport.PQTLSConfig) for the ZAP transport.
// When RequirePQ() (or config "zap.require_pq") is true and certs are missing
// or invalid, it fails closed returning an error wrapping transport.ErrPQRequired.
// When PQ is not required and <component>.cert/.key are unset, it returns (nil, nil).
func MustPQClientTLSConfig(config *util.ViperProxy, component string) (*tls.Config, error) {
	strict := requirePQForConfig(config)
	if config == nil {
		if strict {
			return nil, fmt.Errorf("%w: %s TLS config missing (fail-closed)", transport.ErrPQRequired, component)
		}
		return nil, nil
	}
	certFile, keyFile := config.GetString(component+".cert"), config.GetString(component+".key")
	if certFile == "" || keyFile == "" {
		if strict {
			return nil, fmt.Errorf("%w: %s.cert/.key not configured (fail-closed)", transport.ErrPQRequired, component)
		}
		return nil, nil
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: ClientTLSConfig(%s): load keypair: %v", transport.ErrPQRequired, component, err)
	}
	cfg := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
	if caFile := config.GetString("grpc.ca"); caFile != "" {
		pool, err := certPoolFromFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("%w: ClientTLSConfig(%s): ca: %v", transport.ErrPQRequired, component, err)
		}
		cfg.RootCAs = pool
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
// it dials via transport.DialTLS (PQ TLS 1.3 + X25519MLKEM768) and verifies
// the negotiated handshake state with transport.VerifyPQTLSState. When
// RequirePQ() is active and certs are missing or invalid, it fails closed
// returning an error wrapping transport.ErrPQRequired.
func DialZap(addr, component string) (transport.Conn, error) {
	cfg, err := MustPQClientTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, err
	}
	if cfg != nil {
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
// certs are configured, it serves PQ-secured mTLS (X25519MLKEM768) via
// transport.ListenStreamTLS. When RequirePQ() is active and certs are missing
// or invalid, it fails closed returning an error wrapping transport.ErrPQRequired.
func ListenStreamZap(addr, component string, dispatch transport.Dispatch, stream transport.StreamHandler) (srv *transport.Server, pqTLS bool, err error) {
	tlsCfg, err := MustPQServerTLSConfig(util.GetViper(), component)
	if err != nil {
		return nil, false, err
	}
	if tlsCfg != nil {
		srv, err = transport.ListenStreamTLS("tcp", addr, tlsCfg, dispatch, stream)
		return srv, true, err
	}
	srv, err = transport.ListenStream("tcp", addr, dispatch, stream)
	return srv, false, err
}

// VerifyZapConnPQ verifies that a ZAP connection satisfies PQ TLS requirements:
// whenever conn carries TLS or RequirePQ() is true, transport.VerifyPQTLSState
// must succeed (TLS 1.3 + X25519MLKEM768). Plaintext connections are permitted
// only when RequirePQ() is false and conn.TLS() == nil.
func VerifyZapConnPQ(conn transport.Conn) error {
	if conn == nil {
		return fmt.Errorf("%w: nil ZAP connection", transport.ErrPQRequired)
	}
	st := conn.TLS()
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
