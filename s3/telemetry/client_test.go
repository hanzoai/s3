package telemetry

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"hanzo.ai/s3/s3/pb"
	telemetrywire "hanzo.ai/s3/s3/wire/telemetry"
	"hanzo.ai/s3/telemetry/proto"
	"zap-proto.io/go/transport"
)

type recordingCollector struct {
	mu  sync.Mutex
	got telemetrywire.CollectRequestInput
}

func (r *recordingCollector) Collect(req telemetrywire.CollectRequest) (telemetrywire.CollectResponseInput, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = telemetrywire.CollectRequestInput{
		TopologyId:        req.TopologyId(),
		Version:           req.Version(),
		Os:                req.Os(),
		VolumeServerCount: req.VolumeServerCount(),
		TotalDiskBytes:    req.TotalDiskBytes(),
		TotalVolumeCount:  req.TotalVolumeCount(),
		FilerCount:        req.FilerCount(),
		BrokerCount:       req.BrokerCount(),
		Timestamp:         req.Timestamp(),
	}
	return telemetrywire.CollectResponseInput{Success: true, Message: "ok"}, nil
}

func mintTelemetryPQPair(t *testing.T) (srvCfg, cliCfg *tls.Config) {
	t.Helper()
	caKey, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		t.Fatalf("mldsa.GenerateKey(CA): %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "s3-telemetry-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("CreateCertificate(CA): %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("ParseCertificate(CA): %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	mintLeaf := func(serial int64, cn string) tls.Certificate {
		k, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatalf("mldsa.GenerateKey(%s): %v", cn, err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: cn},
			DNSNames:     []string{"localhost"},
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, k.Public(), caKey)
		if err != nil {
			t.Fatalf("CreateCertificate(%s): %v", cn, err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	}

	srvCfg = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(2, "telemetry-srv")},
		ClientCAs:    pool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
	})
	cliCfg = transport.PurePQTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{mintLeaf(3, "telemetry-cli")},
		RootCAs:      pool,
		ServerName:   "localhost",
	})
	return srvCfg, cliCfg
}

func TestParseZAPEndpointDefaultPort(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"zap://dgx.zt", "dgx.zt:9999"},
		{"zap+pq://dgx.zt/v1/collect", "dgx.zt:9999"},
		{"zap+purepq://[::1]", "[::1]:9999"},
		{"zap://dgx.zt:9182", "dgx.zt:9182"},
		{"zap://dgx.zt:18901/v1/collect", "dgx.zt:18901"},
	}
	for _, tc := range cases {
		got, ok := parseZAPEndpoint(tc.raw)
		if !ok || got != tc.want {
			t.Fatalf("parseZAPEndpoint(%q) = (%q, %v), want (%q, true)", tc.raw, got, ok, tc.want)
		}
	}
}

func TestClientSendTelemetry_PurePQZAP(t *testing.T) {
	srvCfg, cliCfg := mintTelemetryPQPair(t)
	rec := &recordingCollector{}
	srv, err := telemetrywire.ServePurePQ("tcp", "127.0.0.1:0", rec, srvCfg)
	if err != nil {
		t.Fatalf("ServePurePQ: %v", err)
	}
	defer srv.Close()

	for _, scheme := range []string{"zap://", "zap+pq://", "zap+purepq://"} {
		cli := NewClientWithOption(scheme+srv.Addr().String()+"/v1/collect", true, pb.DialOption{TLS: cliCfg})
		cli.SetTopologyId("cluster-topo-42")
		err := cli.SendTelemetry(&proto.TelemetryData{
			Version:           "4.34",
			Os:                "linux/amd64",
			VolumeServerCount: 4,
			TotalDiskBytes:    8192,
			TotalVolumeCount:  16,
			FilerCount:        2,
			BrokerCount:       1,
			Timestamp:         1766831000,
		})
		if err != nil {
			t.Fatalf("%s SendTelemetry: %v", scheme, err)
		}
		rec.mu.Lock()
		got := rec.got
		rec.mu.Unlock()
		if got.TopologyId != "cluster-topo-42" || got.TotalDiskBytes != 8192 || got.VolumeServerCount != 4 {
			t.Fatalf("%s mismatch: %+v", scheme, got)
		}
	}
}

func TestClientSendTelemetry_PurePQZAP_FailClosedWithoutCreds(t *testing.T) {
	cli := NewClientWithOption("zap+purepq://127.0.0.1:1", true, pb.DialOption{TLS: &tls.Config{}})
	err := cli.SendTelemetry(&proto.TelemetryData{
		TopologyId: "topo-1",
		Version:    "4.34",
		Os:         "linux/amd64",
	})
	if !errors.Is(err, transport.ErrPurePQRequired) {
		t.Fatalf("expected ErrPurePQRequired, got %v", err)
	}
}

func TestClientSendTelemetry_HTTPJSONCompat(t *testing.T) {
	var got proto.TelemetryRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	cli := NewClient(ts.URL+"/v1/collect", true)
	cli.SetTopologyId("http-topo")
	if err := cli.SendTelemetry(&proto.TelemetryData{
		Version: "4.34",
		Os:      "darwin/arm64",
	}); err != nil {
		t.Fatalf("HTTP SendTelemetry: %v", err)
	}
	if got.Data == nil || got.Data.TopologyId != "http-topo" {
		t.Fatalf("unexpected HTTP payload: %+v", got)
	}
}
