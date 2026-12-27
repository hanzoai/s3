// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package pb

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"testing"

	"zap-proto.io/go/transport"

	"hanzo.ai/s3/s3/pb/filer_pb"
	"hanzo.ai/s3/s3/pb/filerstub"
	filersvc "hanzo.ai/s3/s3/svc/filer"
	filerwire "hanzo.ai/s3/s3/wire/filer"
)

type benchFilerBackend struct {
	filerstub.FilerServer
	entry *filer_pb.Entry
}

func (b *benchFilerBackend) LookupDirectoryEntry(_ context.Context, _ *filer_pb.LookupDirectoryEntryRequest) (*filer_pb.LookupDirectoryEntryResponse, error) {
	return &filer_pb.LookupDirectoryEntryResponse{Entry: b.entry}, nil
}

func (b *benchFilerBackend) CreateEntry(_ context.Context, _ *filer_pb.CreateEntryRequest) (*filer_pb.CreateEntryResponse, error) {
	return &filer_pb.CreateEntryResponse{}, nil
}

func startBenchPurePQFiler(b *testing.B) (ServerAddress, DialOption) {
	b.Helper()
	pki := generateTestMLDSA65PKI(b, "filer.bench.internal")

	srvCfg := pureServiceConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cert},
		ClientCAs:    pki.caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	cliCfg := pureServiceConfig(&tls.Config{
		Certificates: []tls.Certificate{pki.cert},
		RootCAs:      pki.caPool,
		ServerName:   "filer.bench.internal",
	})

	backend := &benchFilerBackend{
		entry: &filer_pb.Entry{
			Name: "blob.bin",
			Attributes: &filer_pb.FuseAttributes{
				FileSize: 4096,
				Mtime:    1798300000,
				FileMode: 0644,
				Mime:     "application/octet-stream",
			},
			Content: make([]byte, 4096),
		},
	}
	dispatch := filerwire.Dispatch(filersvc.NewServerBackend(backend))
	srv, err := transport.ListenStreamPurePQ("tcp", "127.0.0.1:0", srvCfg, dispatch, nil)
	if err != nil {
		b.Fatalf("ListenStreamPurePQ: %v", err)
	}
	b.Cleanup(func() { _ = srv.Close() })

	host, portStr, err := net.SplitHostPort(srv.Addr().String())
	if err != nil {
		b.Fatalf("SplitHostPort: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		b.Fatalf("Atoi: %v", err)
	}
	addr := NewServerAddress(host, port, port)
	opt := DialOption{TLS: cliCfg}

	// Warm the pooled Pure-PQ connection before timing.
	if err := WithGrpcFilerClient(false, 0, addr, opt, func(cli filer_pb.HanzoFilerClient) error {
		_, err := cli.LookupDirectoryEntry(context.Background(), &filer_pb.LookupDirectoryEntryRequest{
			Directory: "/buckets/bench",
			Name:      "blob.bin",
		})
		return err
	}); err != nil {
		b.Fatalf("warm LookupDirectoryEntry: %v", err)
	}
	return addr, opt
}

func BenchmarkWithGrpcFilerClient_PurePQ_Lookup(b *testing.B) {
	addr, opt := startBenchPurePQFiler(b)
	ctx := context.Background()
	req := &filer_pb.LookupDirectoryEntryRequest{Directory: "/buckets/bench", Name: "blob.bin"}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := WithGrpcFilerClient(false, 0, addr, opt, func(cli filer_pb.HanzoFilerClient) error {
			resp, err := cli.LookupDirectoryEntry(ctx, req)
			if err != nil || resp.Entry == nil {
				return err
			}
			return nil
		}); err != nil {
			b.Fatalf("LookupDirectoryEntry: %v", err)
		}
	}
}

func BenchmarkWithGrpcFilerClient_PurePQ_Lookup_Parallel(b *testing.B) {
	addr, opt := startBenchPurePQFiler(b)
	ctx := context.Background()
	req := &filer_pb.LookupDirectoryEntryRequest{Directory: "/buckets/bench", Name: "blob.bin"}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if err := WithGrpcFilerClient(false, 0, addr, opt, func(cli filer_pb.HanzoFilerClient) error {
				resp, err := cli.LookupDirectoryEntry(ctx, req)
				if err != nil || resp.Entry == nil {
					return err
				}
				return nil
			}); err != nil {
				b.Fatalf("LookupDirectoryEntry: %v", err)
			}
		}
	})
}

func BenchmarkWithGrpcFilerClient_PurePQ_CreateEntry_4KiB(b *testing.B) {
	addr, opt := startBenchPurePQFiler(b)
	ctx := context.Background()
	req := &filer_pb.CreateEntryRequest{
		Directory: "/buckets/bench",
		Entry: &filer_pb.Entry{
			Name: "blob.bin",
			Attributes: &filer_pb.FuseAttributes{
				FileSize: 4096,
				Mtime:    1798300000,
				FileMode: 0644,
				Mime:     "application/octet-stream",
			},
			Content: make([]byte, 4096),
		},
	}

	b.SetBytes(4096)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := WithGrpcFilerClient(false, 0, addr, opt, func(cli filer_pb.HanzoFilerClient) error {
			_, err := cli.CreateEntry(ctx, req)
			return err
		}); err != nil {
			b.Fatalf("CreateEntry: %v", err)
		}
	}
}
