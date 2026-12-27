package api

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	telemetrywire "hanzo.ai/s3/s3/wire/telemetry"
	"hanzo.ai/s3/telemetry/proto"
	"zap-proto.io/go/transport"
)

// DefaultPQTLSPath is the canonical fleet Pure-PQ mTLS 1.3 bundle directory.
const DefaultPQTLSPath = "/etc/hanzo/pq-zap-tls"

// Collect implements telemetrywire.Collector so Handler can serve telemetry
// over native Pure-PQ mTLS 1.3 ZAP directly into PrometheusStorage.
func (h *Handler) Collect(req telemetrywire.CollectRequest) (telemetrywire.CollectResponseInput, error) {
	data := &proto.TelemetryData{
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
	if data.TopologyId == "" || data.Version == "" || data.Os == "" {
		return telemetrywire.CollectResponseInput{}, fmt.Errorf("missing required fields")
	}
	if data.Timestamp == 0 {
		data.Timestamp = time.Now().Unix()
	}
	if err := h.storage.StoreTelemetry(data); err != nil {
		return telemetrywire.CollectResponseInput{}, fmt.Errorf("failed to store data: %w", err)
	}
	return telemetrywire.CollectResponseInput{
		Success: true,
		Message: "Telemetry data received",
	}, nil
}

// ServeZAPPurePQ starts the Pure-PQ mTLS 1.3 ZAP listener for HanzoTelemetry.
func ServeZAPPurePQ(addr string, h *Handler, tlsCfg *tls.Config) (*transport.Server, error) {
	return telemetrywire.ServePurePQ("tcp", addr, h, tlsCfg)
}

func isMLDSACert(cert *x509.Certificate, isCA bool) bool {
	if cert == nil || cert.IsCA != isCA || (cert.SignatureAlgorithm != x509.MLDSA65 && cert.SignatureAlgorithm != x509.MLDSA87) {
		return false
	}
	key, ok := cert.PublicKey.(*mldsa.PublicKey)
	return ok && key != nil && (key.Parameters() == mldsa.MLDSA65() || (isCA && key.Parameters() == mldsa.MLDSA87()))
}

// LoadPurePQServerTLSConfig loads a fail-closed Pure-PQ mTLS 1.3 server
// *tls.Config (TLS 1.3 + MLKEM1024 + FIPS 204 ML-DSA-65 leaf / ML-DSA-65/87 CA).
// When certFile, keyFile, and caFile are all empty, it falls back to
// DefaultPQTLSPath ({tls.crt,tls.key,ca.crt}) if present on disk.
func LoadPurePQServerTLSConfig(certFile, keyFile, caFile string) (*tls.Config, error) {
	certFile = strings.TrimSpace(certFile)
	keyFile = strings.TrimSpace(keyFile)
	caFile = strings.TrimSpace(caFile)
	if certFile == "" && keyFile == "" && caFile == "" {
		certFile = filepath.Join(DefaultPQTLSPath, "tls.crt")
		keyFile = filepath.Join(DefaultPQTLSPath, "tls.key")
		caFile = filepath.Join(DefaultPQTLSPath, "ca.crt")
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf("%w: zap-cert, zap-key, and zap-ca are all required", transport.ErrPurePQRequired)
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%w: load telemetry server keypair: %v", transport.ErrPurePQRequired, err)
	}
	if len(cert.Certificate) == 0 {
		return nil, fmt.Errorf("%w: empty server certificate chain", transport.ErrPurePQRequired)
	}
	for i, der := range cert.Certificate {
		parsed, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("%w: parse server cert[%d]: %v", transport.ErrPurePQRequired, i, err)
		}
		if !isMLDSACert(parsed, i > 0) {
			return nil, fmt.Errorf("%w: server cert[%d] must use ML-DSA-65 workload / ML-DSA-65/87 CA", transport.ErrPurePQRequired, i)
		}
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("%w: read zap-ca %q: %v", transport.ErrPurePQRequired, caFile, err)
	}
	pool := x509.NewCertPool()
	found := 0
	for rest := caPEM; len(rest) > 0; {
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
			return nil, fmt.Errorf("%w: parse zap-ca cert[%d]: %v", transport.ErrPurePQRequired, found, err)
		}
		if !isMLDSACert(parsed, true) {
			return nil, fmt.Errorf("%w: zap-ca cert[%d] must be ML-DSA-65/87 CA", transport.ErrPurePQRequired, found)
		}
		pool.AddCert(parsed)
		found++
	}
	if found == 0 {
		return nil, fmt.Errorf("%w: no CA certificates found in %s", transport.ErrPurePQRequired, caFile)
	}
	return transport.PurePQTLSConfig(&tls.Config{
		Certificates:           []tls.Certificate{cert},
		ClientCAs:              pool,
		ClientAuth:             tls.RequireAndVerifyClientCert,
		MinVersion:             tls.VersionTLS13,
		MaxVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}), nil
}
