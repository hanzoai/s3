package s3server

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/util"
)

type testPurePQPKI struct {
	caPath     string
	certPath   string
	keyPath    string
	serverCert tls.Certificate
	clientCert tls.Certificate
	caPool     *x509.CertPool
}

func mintServerTestMLDSA65PKI(t *testing.T, cn string) testPurePQPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3-test-pure-pq-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}

	leafKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(leaf): %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     []string{"localhost", cn},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	certPath := filepath.Join(dir, "leaf.crt")
	keyPath := filepath.Join(dir, "leaf.key")
	if err := os.WriteFile(certPath, leafPEM, 0o600); err != nil {
		t.Fatalf("write leaf.crt: %v", err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatalf("write leaf.key: %v", err)
	}

	tlsCert, err := tls.X509KeyPair(leafPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return testPurePQPKI{
		caPath:     caPath,
		certPath:   certPath,
		keyPath:    keyPath,
		serverCert: tlsCert,
		clientCert: tlsCert,
		caPool:     pool,
	}
}

func installFilerPurePQTestPKI(t *testing.T) *tls.Config {
	t.Helper()
	pki := mintServerTestMLDSA65PKI(t, "filer.hanzo.test")

	v := util.GetViper()
	prevCA := v.GetString("grpc.ca")
	prevCert := v.GetString("grpc.filer.cert")
	prevKey := v.GetString("grpc.filer.key")
	prevAllowed := v.GetString("grpc.filer.allowed_commonNames")
	t.Cleanup(func() {
		v.Set("grpc.ca", prevCA)
		v.Set("grpc.filer.cert", prevCert)
		v.Set("grpc.filer.key", prevKey)
		v.Set("grpc.filer.allowed_commonNames", prevAllowed)
	})
	v.Set("grpc.ca", pki.caPath)
	v.Set("grpc.filer.cert", pki.certPath)
	v.Set("grpc.filer.key", pki.keyPath)
	v.Set("grpc.filer.allowed_commonNames", "")

	srvTLS, err := pb.MustPQServerTLSConfig(v, "grpc.filer")
	if err != nil {
		t.Fatalf("MustPQServerTLSConfig(grpc.filer): %v", err)
	}
	return srvTLS
}
