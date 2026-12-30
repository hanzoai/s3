package pb

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"

	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/util"
)

func TestPQTLSConfig_HanzoPQTlsDirFallback(t *testing.T) {
	origDefault := defaultPQTLSPath
	t.Cleanup(func() { defaultPQTLSPath = origDefault })
	defaultPQTLSPath = filepath.Join(t.TempDir(), "nonexistent-default-bundle")

	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")

	envPKI := generateTestMLDSA65PKI(t, DefaultPQTLSServerName)
	envDir := stagePQBundleDir(t, envPKI)
	t.Setenv("HANZO_PQ_TLS_DIR", envDir)

	emptyVP := &util.ViperProxy{Viper: viper.New()}
	components := []string{"grpc.master", "grpc.volume", "grpc.filer", "grpc.s3", "grpc.client"}

	for _, component := range components {
		srvCfg, err := MustPQServerTLSConfig(emptyVP, component)
		if err != nil {
			t.Fatalf("MustPQServerTLSConfig(%s) via HANZO_PQ_TLS_DIR: %v", component, err)
		}
		if len(srvCfg.CurvePreferences) != 1 || srvCfg.CurvePreferences[0] != tls.MLKEM1024 {
			t.Fatalf("server(%s) curves = %v, want [MLKEM1024]", component, srvCfg.CurvePreferences)
		}
		if srvCfg.ClientAuth != tls.RequireAndVerifyClientCert {
			t.Fatalf("server(%s) ClientAuth = %v, want RequireAndVerifyClientCert", component, srvCfg.ClientAuth)
		}

		cliCfg, err := MustPQClientTLSConfig(emptyVP, component)
		if err != nil {
			t.Fatalf("MustPQClientTLSConfig(%s) via HANZO_PQ_TLS_DIR: %v", component, err)
		}
		if len(cliCfg.CurvePreferences) != 1 || cliCfg.CurvePreferences[0] != tls.MLKEM1024 {
			t.Fatalf("client(%s) curves = %v, want [MLKEM1024]", component, cliCfg.CurvePreferences)
		}
		if cliCfg.ServerName != DefaultPQTLSServerName {
			t.Fatalf("client(%s) ServerName = %q, want %q", component, cliCfg.ServerName, DefaultPQTLSServerName)
		}

		// Verify ServerTLSConfig and ClientTLSConfig wrappers succeed without fataling.
		if got := ServerTLSConfig(emptyVP, component); got == nil {
			t.Fatalf("ServerTLSConfig(%s) returned nil", component)
		}
		if got := ClientTLSConfig(emptyVP, component); got == nil {
			t.Fatalf("ClientTLSConfig(%s) returned nil", component)
		}

		// Complete a live mutual Pure-PQ TLS 1.3 handshake over an in-memory pipe.
		a, b := net.Pipe()
		deadline := time.Now().Add(5 * time.Second)
		_ = a.SetDeadline(deadline)
		_ = b.SetDeadline(deadline)
		srvConn, cliConn := tls.Server(a, srvCfg), tls.Client(b, cliCfg)
		done := make(chan error, 1)
		go func() { done <- srvConn.Handshake() }()
		if err := cliConn.Handshake(); err != nil {
			a.Close()
			b.Close()
			t.Fatalf("HANZO_PQ_TLS_DIR mTLS handshake(%s) client: %v", component, err)
		}
		if err := <-done; err != nil {
			a.Close()
			b.Close()
			t.Fatalf("HANZO_PQ_TLS_DIR mTLS handshake(%s) server: %v", component, err)
		}
		st := cliConn.ConnectionState()
		a.Close()
		b.Close()
		if st.CurveID != tls.MLKEM1024 || len(st.VerifiedChains) == 0 {
			t.Fatalf("HANZO_PQ_TLS_DIR handshake(%s) did not negotiate verified MLKEM1024: %+v", component, st)
		}
	}
}

func TestPQTLSConfig_ExplicitSecurityTomlTakesPrecedenceOverEnvDir(t *testing.T) {
	origDefault := defaultPQTLSPath
	t.Cleanup(func() { defaultPQTLSPath = origDefault })
	defaultPQTLSPath = filepath.Join(t.TempDir(), "nonexistent-default-bundle")

	envPKI := generateTestMLDSA65PKI(t, "env.fallback.internal")
	envDir := stagePQBundleDir(t, envPKI)
	t.Setenv("HANZO_PQ_TLS_DIR", envDir)
	t.Setenv("HANZO_ZAP_TLS_SERVER_NAME", "")

	explicitPKI := generateTestMLDSA65PKI(t, "explicit.security.toml")
	vp := &util.ViperProxy{Viper: viper.New()}
	vp.Set("grpc.ca", explicitPKI.caPath)
	vp.Set("grpc.volume.cert", explicitPKI.certPath)
	vp.Set("grpc.volume.key", explicitPKI.keyPath)
	vp.Set("grpc.server_name", "explicit.security.toml")

	srvCfg, err := MustPQServerTLSConfig(vp, "grpc.volume")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig explicit override: %v", err)
	}
	srvLeaf, err := x509.ParseCertificate(srvCfg.Certificates[0].Certificate[0])
	if err != nil || srvLeaf.Subject.CommonName != "explicit.security.toml" {
		t.Fatalf("server leaf CN = %q (err=%v), want explicit.security.toml", srvLeaf.Subject.CommonName, err)
	}

	cliCfg, err := MustPQClientTLSConfig(vp, "grpc.volume")
	if err != nil {
		t.Fatalf("MustPQClientTLSConfig explicit override: %v", err)
	}
	cliLeaf, err := x509.ParseCertificate(cliCfg.Certificates[0].Certificate[0])
	if err != nil || cliLeaf.Subject.CommonName != "explicit.security.toml" {
		t.Fatalf("client leaf CN = %q (err=%v), want explicit.security.toml", cliLeaf.Subject.CommonName, err)
	}
	if cliCfg.ServerName != "explicit.security.toml" {
		t.Fatalf("client ServerName = %q, want explicit.security.toml", cliCfg.ServerName)
	}

	// Explicit security.toml must still win even if HANZO_PQ_TLS_DIR points to a nonexistent path.
	t.Setenv("HANZO_PQ_TLS_DIR", filepath.Join(t.TempDir(), "does-not-exist"))
	if _, err := MustPQServerTLSConfig(vp, "grpc.volume"); err != nil {
		t.Fatalf("MustPQServerTLSConfig with broken HANZO_PQ_TLS_DIR: %v", err)
	}
	if _, err := MustPQClientTLSConfig(vp, "grpc.volume"); err != nil {
		t.Fatalf("MustPQClientTLSConfig with broken HANZO_PQ_TLS_DIR: %v", err)
	}
}

func TestPQTLSConfig_FailClosedWhenNeitherConfiguredOrKeyMissing(t *testing.T) {
	origDefault := defaultPQTLSPath
	t.Cleanup(func() { defaultPQTLSPath = origDefault })

	emptyVP := &util.ViperProxy{Viper: viper.New()}

	// 1. Neither security.toml nor HANZO_PQ_TLS_DIR nor DefaultPQTLSPath configured.
	defaultPQTLSPath = filepath.Join(t.TempDir(), "missing-default")
	t.Setenv("HANZO_PQ_TLS_DIR", "")
	if cfg, err := MustPQServerTLSConfig(emptyVP, "grpc.volume"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("unconfigured server = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(emptyVP, "grpc.master"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("unconfigured client = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}

	// 2. HANZO_PQ_TLS_DIR set to a directory missing tls.key must fail closed
	//    even when defaultPQTLSPath holds a valid bundle (no silent fallthrough).
	validPKI := generateTestMLDSA65PKI(t, DefaultPQTLSServerName)
	defaultPQTLSPath = stagePQBundleDir(t, validPKI)

	missingKeyDir := stagePQBundleDir(t, validPKI)
	if err := os.Remove(filepath.Join(missingKeyDir, "tls.key")); err != nil {
		t.Fatalf("remove tls.key: %v", err)
	}
	t.Setenv("HANZO_PQ_TLS_DIR", missingKeyDir)
	if cfg, err := MustPQServerTLSConfig(emptyVP, "grpc.volume"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("missing tls.key server = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(emptyVP, "grpc.volume"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("missing tls.key client = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}

	// 3. Classical non-ML-DSA bundle in HANZO_PQ_TLS_DIR must also fail closed.
	classicalDir := stagePQBundleDir(t, generateTestPKI(t, DefaultPQTLSServerName))
	t.Setenv("HANZO_PQ_TLS_DIR", classicalDir)
	if cfg, err := MustPQServerTLSConfig(emptyVP, "grpc.volume"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("classical HANZO_PQ_TLS_DIR server = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}
	if cfg, err := MustPQClientTLSConfig(emptyVP, "grpc.master"); !errors.Is(err, transport.ErrPurePQRequired) || cfg != nil {
		t.Fatalf("classical HANZO_PQ_TLS_DIR client = (%v, %v), want (nil, ErrPurePQRequired)", cfg, err)
	}
}
