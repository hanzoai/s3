// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package s3api

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"math/big"
	"net"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/filer_pb"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	filerwire "hanzo.ai/s3/s3/wire/filer"
	"hanzo.ai/s3/s3/wire/filer/filerstream"
	"zap-proto.io/go/transport"
)

// StartTestFiler serves a filer over authenticated ZAP using an isolated CA.
// The dual-stack tests use the same server identity for the object service.
func StartTestFiler(tb testing.TB, filerImpl filer_pb.HanzoFilerServer) (pb.ServerAddress, pb.DialOption, *tls.Config) {
	tb.Helper()
	srvCert, cliCert, pool := mintDualStackMLDSA65PKI(tb)
	filerSrvTLS := &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	}
	filerCliTLS := &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "s3.hanzo.svc",
	}
	filerDialOpt := pb.DialOption{TLS: filerCliTLS}

	filerSrv, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", filerSrvTLS,
		filerwire.Dispatch(filersvc.NewServerBackend(filerImpl)),
		filerstream.Handler(filersvc.NewStreamServer(filerImpl)))
	if err != nil {
		tb.Fatalf("listen filer ZAP: %v", err)
	}
	tb.Cleanup(func() { _ = filerSrv.Close() })
	filerPort := filerSrv.Addr().(*net.TCPAddr).Port
	filerAddr := pb.ServerAddress(fmt.Sprintf("127.0.0.1:8888.%d", filerPort))
	return filerAddr, filerDialOpt, filerSrvTLS
}

func mintDualStackMLDSA65PKI(tb testing.TB) (srvCert, cliCert tls.Certificate, pool *x509.CertPool) {
	tb.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		tb.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-dual-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		tb.Fatalf("create CA: %v", err)
	}
	caCert, _ := x509.ParseCertificate(caDER)

	mint := func(serial int64, cn string, eku x509.ExtKeyUsage) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			tb.Fatalf("mldsa leaf: %v", err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{eku},
			DNSNames:     []string{"localhost", cn},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			tb.Fatalf("create leaf: %v", err)
		}
		leaf, _ := x509.ParseCertificate(der)
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}

	pool = x509.NewCertPool()
	pool.AddCert(caCert)
	return mint(2, "s3.hanzo.svc", x509.ExtKeyUsageServerAuth),
		mint(3, "cloud.hanzo.svc", x509.ExtKeyUsageClientAuth),
		pool
}
