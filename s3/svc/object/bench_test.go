// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package object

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

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/s3api/s3_constants"
)

func mintBenchMLDSA65PKI(tb testing.TB, serverCN, clientCN string) (serverCert, clientCert tls.Certificate, caPool *x509.CertPool) {
	tb.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		tb.Fatalf("mldsa CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hanzo-s3-bench-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		tb.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		tb.Fatalf("parse CA cert: %v", err)
	}

	mintLeaf := func(serial int64, cn string, eku x509.ExtKeyUsage) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			tb.Fatalf("mldsa leaf key: %v", err)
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
			tb.Fatalf("create leaf %s: %v", cn, err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			tb.Fatalf("parse leaf %s: %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf}
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return mintLeaf(2, serverCN, x509.ExtKeyUsageServerAuth),
		mintLeaf(3, clientCN, x509.ExtKeyUsageClientAuth),
		pool
}

func startBenchPurePQObjectClient(b *testing.B, store ObjectStore) *Client {
	b.Helper()
	srvCert, cliCert, pool := mintBenchMLDSA65PKI(b, "s3.bench.internal", "client.bench.internal")
	srv, err := ServePurePQ("tcp", "127.0.0.1:0", store, &tls.Config{
		Certificates: []tls.Certificate{srvCert},
		ClientCAs:    pool,
	})
	if err != nil {
		b.Fatalf("ServePurePQ: %v", err)
	}
	b.Cleanup(func() { _ = srv.Close() })

	cli, err := DialPurePQ("tcp", srv.Addr().String(), &tls.Config{
		Certificates: []tls.Certificate{cliCert},
		RootCAs:      pool,
		ServerName:   "s3.bench.internal",
	})
	if err != nil {
		b.Fatalf("DialPurePQ: %v", err)
	}
	b.Cleanup(func() { _ = cli.Close() })
	return cli
}

func BenchmarkObjectZAP_PurePQ_StatObject(b *testing.B) {
	store := newMemStore()
	cli := startBenchPurePQObjectClient(b, store)
	_ = cli.MakeBucket("vfs", "")
	if _, err := cli.PutObject("vfs", "git/hanzoai/s3.git/HEAD", []byte("ref: refs/heads/main\n"), "text/plain"); err != nil {
		b.Fatalf("seed PutObject: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := cli.StatObject("vfs", "git/hanzoai/s3.git/HEAD"); err != nil {
			b.Fatalf("StatObject: %v", err)
		}
	}
}

func benchmarkObjectZAPPurePQGet(b *testing.B, size int, parallel bool) {
	store := newMemStore()
	cli := startBenchPurePQObjectClient(b, store)
	_ = cli.MakeBucket("vfs", "")
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	if _, err := cli.PutObject("vfs", "obj.bin", payload, "application/octet-stream"); err != nil {
		b.Fatalf("seed PutObject: %v", err)
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	if parallel {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				got, _, _, err := cli.GetObject("vfs", "obj.bin")
				if err != nil || len(got) != size {
					b.Fatalf("GetObject err=%v len=%d", err, len(got))
				}
			}
		})
		return
	}
	for i := 0; i < b.N; i++ {
		got, _, _, err := cli.GetObject("vfs", "obj.bin")
		if err != nil || len(got) != size {
			b.Fatalf("GetObject err=%v len=%d", err, len(got))
		}
	}
}

func benchmarkObjectZAPPurePQPut(b *testing.B, size int, parallel bool) {
	store := newMemStore()
	cli := startBenchPurePQObjectClient(b, store)
	_ = cli.MakeBucket("vfs", "")
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i*17 + 3)
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	b.ResetTimer()
	if parallel {
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := cli.PutObject("vfs", "obj.bin", payload, "application/octet-stream"); err != nil {
					b.Fatalf("PutObject: %v", err)
				}
			}
		})
		return
	}
	for i := 0; i < b.N; i++ {
		if _, err := cli.PutObject("vfs", "obj.bin", payload, "application/octet-stream"); err != nil {
			b.Fatalf("PutObject: %v", err)
		}
	}
}

func BenchmarkObjectZAP_PurePQ_GetObject_4KiB(b *testing.B)  { benchmarkObjectZAPPurePQGet(b, 4*1024, false) }
func BenchmarkObjectZAP_PurePQ_GetObject_64KiB(b *testing.B) { benchmarkObjectZAPPurePQGet(b, 64*1024, false) }
func BenchmarkObjectZAP_PurePQ_GetObject_4MiB(b *testing.B)  { benchmarkObjectZAPPurePQGet(b, 4*1024*1024, false) }
func BenchmarkObjectZAP_PurePQ_GetObject_64KiB_Parallel(b *testing.B) {
	benchmarkObjectZAPPurePQGet(b, 64*1024, true)
}

func BenchmarkObjectZAP_PurePQ_PutObject_4KiB(b *testing.B)  { benchmarkObjectZAPPurePQPut(b, 4*1024, false) }
func BenchmarkObjectZAP_PurePQ_PutObject_64KiB(b *testing.B) { benchmarkObjectZAPPurePQPut(b, 64*1024, false) }
func BenchmarkObjectZAP_PurePQ_PutObject_4MiB(b *testing.B)  { benchmarkObjectZAPPurePQPut(b, 4*1024*1024, false) }
func BenchmarkObjectZAP_PurePQ_PutObject_64KiB_Parallel(b *testing.B) {
	benchmarkObjectZAPPurePQPut(b, 64*1024, true)
}

func BenchmarkObjectZAP_PurePQ_ListObjects_100(b *testing.B) {
	store := newMemStore()
	cli := startBenchPurePQObjectClient(b, store)
	_ = cli.MakeBucket("vfs", "")
	for i := 0; i < 100; i++ {
		if _, err := cli.PutObject("vfs", fmt.Sprintf("dir/file-%03d.bin", i), []byte("x"), "application/octet-stream"); err != nil {
			b.Fatalf("seed PutObject: %v", err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := cli.ListObjects("vfs", ListOptions{Prefix: "dir/", MaxKeys: 100})
		if err != nil || len(res.Objects) != 100 {
			b.Fatalf("ListObjects err=%v n=%d", err, len(res.Objects))
		}
	}
}

func BenchmarkFilerStore_HotHelpers(b *testing.B) {
	b.Run("normalizeObjectKey", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			k, err := normalizeObjectKey("/repos/hanzoai/s3.git/objects/pack/pack-abc123.idx")
			if err != nil || k == "" {
				b.Fatal(err)
			}
		}
	})
	b.Run("extractMetadata_NoUserMeta", func(b *testing.B) {
		entry := &filer_pb.Entry{
			Name: "weights.safetensors",
			Extended: map[string][]byte{
				s3_constants.ExtETagKey: []byte("d41d8cd98f00b204e9800998ecf8427e"),
				"Cache-Control":         []byte("public, max-age=3600"),
				"Content-Type":          []byte("application/octet-stream"),
			},
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			cc, m := extractMetadata(entry)
			if cc == "" || m != nil {
				b.Fatalf("unexpected cc=%q m=%v", cc, m)
			}
		}
	})
	b.Run("extractMetadata_WithUserMeta", func(b *testing.B) {
		entry := &filer_pb.Entry{
			Name: "weights.safetensors",
			Extended: map[string][]byte{
				s3_constants.ExtETagKey:                 []byte("d41d8cd98f00b204e9800998ecf8427e"),
				s3_constants.AmzUserMetaPrefix + "Sha":  []byte("abcdef0123456789"),
				s3_constants.AmzUserMetaPrefix + "Repo": []byte("hanzoai/s3"),
			},
		}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, m := extractMetadata(entry)
			if len(m) != 2 {
				b.Fatalf("unexpected m=%v", m)
			}
		}
	})
}
