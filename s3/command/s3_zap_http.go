// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

package command

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/zaphttpserver"
)

// s3TransportPolicy captures the resolved S3 gateway listener policy after
// combining CLI flags with S3_ZAP_HTTP_PORT, HANZO_ZAP_REQUIRE_PQ (default
// true: Strict Pure-PQ), S3_ALLOW_PLAINTEXT_HTTP (default false),
// HANZO_ALLOW_HYBRID_CRYPTO (default false), and HANZO_ALLOW_LEGACY_CRYPTO
// (default false).
//
// Strict Pure-PQ is the default: plaintext S3 HTTP (:9000 / :8333) is DISABLED
// unless explicitly opted in via S3_ALLOW_PLAINTEXT_HTTP=true or
// HANZO_ZAP_REQUIRE_PQ=false. NIST P-256 remains strictly banned
// unconditionally under ALL crypto modes.
//
// Internal cluster HTTP ports (master :9333, filer :8888, volume :18080) are
// intentionally NOT disabled by HANZO_ZAP_REQUIRE_PQ:
//   - All master/filer/volume RPCs already run over unconditional Pure-PQ mTLS
//     1.3 ZAP (pb.ListenStreamZap on :29333 / :18888 / :28080).
//   - Cross-pod chunk data uploads/downloads (s3/operation, s3/filer) still
//     transfer blobs over the volume HTTP(S) port (guarded by https.volume.*
//     and pod-to-pod NetworkPolicy), and k8s/quasar probes hit master /healthz
//     and /cluster/writer.
//   - Operators who want to disable master/filer REST APIs already have
//     -disableHttp=true and https.{master,filer,volume,client}.* mTLS.
type s3TransportPolicy struct {
	ZapHTTPPort        int
	ZapObjectPort      int
	RequirePQ          bool
	AllowPlaintextHTTP bool
	AllowHybridCrypto  bool
	AllowLegacyCrypto  bool
	HasHTTPS           bool
	StartPlaintextHTTP bool
	NeedMainPortListen bool
}

func envBoolTrue(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return strings.EqualFold(v, "true") || v == "1" || strings.EqualFold(v, "yes")
}

func envBoolDefaultTrue(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return true
	}
	return !(strings.EqualFold(v, "false") || v == "0" || strings.EqualFold(v, "no"))
}

// resolveZapHTTPPort returns the Pure-PQ ZAP-HTTP listen port from the CLI flag
// (-s3.zap-http.port / -zap-http.port) or falls back to S3_ZAP_HTTP_PORT.
func (s3opt *S3Options) resolveZapHTTPPort() (int, error) {
	if s3opt.zapHttpPort != nil && *s3opt.zapHttpPort != 0 {
		if *s3opt.zapHttpPort < 0 || *s3opt.zapHttpPort > 65535 {
			return 0, fmt.Errorf("invalid zap-http.port %d: must be in [0, 65535]", *s3opt.zapHttpPort)
		}
		return *s3opt.zapHttpPort, nil
	}
	raw := strings.TrimSpace(os.Getenv("S3_ZAP_HTTP_PORT"))
	if raw == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 0 || port > 65535 {
		return 0, fmt.Errorf("invalid S3_ZAP_HTTP_PORT %q: must be an integer in [0, 65535]", raw)
	}
	return port, nil
}

// resolveS3TransportPolicy evaluates listener requirements and enforces
// fail-closed startup under the default Strict Pure-PQ policy
// (HANZO_ZAP_REQUIRE_PQ defaults to true; plaintext S3 HTTP is disabled unless
// S3_ALLOW_PLAINTEXT_HTTP=true or HANZO_ZAP_REQUIRE_PQ=false).
func resolveS3TransportPolicy(s3opt *S3Options) (s3TransportPolicy, error) {
	if s3opt == nil {
		return s3TransportPolicy{}, errors.New("s3 options are nil")
	}

	zapHTTPPort, err := s3opt.resolveZapHTTPPort()
	if err != nil {
		return s3TransportPolicy{}, err
	}

	zapObjectPort := 0
	if s3opt.zapPort != nil {
		if *s3opt.zapPort < 0 || *s3opt.zapPort > 65535 {
			return s3TransportPolicy{}, fmt.Errorf("invalid zap.port %d: must be in [0, 65535]", *s3opt.zapPort)
		}
		zapObjectPort = *s3opt.zapPort
	}

	requirePQ := envBoolDefaultTrue("HANZO_ZAP_REQUIRE_PQ")
	allowPlaintext := envBoolTrue("S3_ALLOW_PLAINTEXT_HTTP")
	cryptoPolicy := zaphttpserver.ResolveCryptoPolicy()
	hasHTTPS := s3opt.tlsPrivateKey != nil && strings.TrimSpace(*s3opt.tlsPrivateKey) != ""
	portHttps := 0
	if s3opt.portHttps != nil {
		portHttps = *s3opt.portHttps
	}
	httpPort := 0
	if s3opt.port != nil {
		httpPort = *s3opt.port
	}

	if requirePQ && !allowPlaintext && zapHTTPPort == 0 && zapObjectPort == 0 {
		return s3TransportPolicy{}, errors.New(
			"strict Pure-PQ is enabled by default (HANZO_ZAP_REQUIRE_PQ!=false) and requires -s3.zap-http.port (or S3_ZAP_HTTP_PORT) and/or -s3.zap.port to be configured; refusing to start with zero Pure-PQ ZAP listeners (set S3_ALLOW_PLAINTEXT_HTTP=true or HANZO_ZAP_REQUIRE_PQ=false to opt in to plaintext S3 HTTP)",
		)
	}

	wouldNormallyStartPlaintext := !hasHTTPS || portHttps > 0
	startPlaintextHTTP := wouldNormallyStartPlaintext && (!requirePQ || allowPlaintext)
	needMainPortListen := startPlaintextHTTP || (hasHTTPS && portHttps == 0)

	if zapHTTPPort > 0 {
		if zapObjectPort > 0 && zapHTTPPort == zapObjectPort {
			return s3TransportPolicy{}, fmt.Errorf("zap-http.port (%d) cannot be the same as zap.port (%d)", zapHTTPPort, zapObjectPort)
		}
		if needMainPortListen && httpPort > 0 && zapHTTPPort == httpPort {
			return s3TransportPolicy{}, fmt.Errorf("zap-http.port (%d) cannot be the same as s3 port (%d)", zapHTTPPort, httpPort)
		}
		if hasHTTPS && portHttps > 0 && zapHTTPPort == portHttps {
			return s3TransportPolicy{}, fmt.Errorf("zap-http.port (%d) cannot be the same as s3 port.https (%d)", zapHTTPPort, portHttps)
		}
	}

	return s3TransportPolicy{
		ZapHTTPPort:        zapHTTPPort,
		ZapObjectPort:      zapObjectPort,
		RequirePQ:          requirePQ,
		AllowPlaintextHTTP: allowPlaintext,
		AllowHybridCrypto:  cryptoPolicy.AllowHybrid,
		AllowLegacyCrypto:  cryptoPolicy.AllowLegacy,
		HasHTTPS:           hasHTTPS,
		StartPlaintextHTTP: startPlaintextHTTP,
		NeedMainPortListen: needMainPortListen,
	}, nil
}

// resolveS3ZapHTTPTLS loads the mTLS 1.3 TLS config for S3 ZAP-HTTP governed
// by zaphttpserver.ResolveCryptoPolicy() (Strict Pure-PQ by default; hybrid or
// classical TLS requires explicit HANZO_ALLOW_HYBRID_CRYPTO=true /
// HANZO_ALLOW_LEGACY_CRYPTO=true opt-in; NIST P-256 is banned under ALL modes).
// It prefers the grpc.s3 credentials in viper/security.toml (sharing exact
// identity material with -s3.zap.port=18901) when configured, and otherwise
// falls back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*, and HANZO_PQ_TLS_DIR.
// Always fails closed on missing, P-256, or (in default mode) non-ML-DSA-65 certs.
func resolveS3ZapHTTPTLS() (*tls.Config, error) {
	policy := zaphttpserver.ResolveCryptoPolicy()
	v := util.GetViper()
	if v != nil && (strings.TrimSpace(v.GetString("grpc.s3.cert")) != "" || strings.TrimSpace(v.GetString("grpc.s3.key")) != "") {
		if policy.StrictPurePQ() {
			return pb.MustPQServerTLSConfig(v, "grpc.s3")
		}
		return zaphttpserver.LoadServerTLS(v.GetString("grpc.s3.cert"), v.GetString("grpc.s3.key"), v.GetString("grpc.ca"))
	}
	return zaphttpserver.LoadServerTLS("", "", "")
}

func startS3ZapHTTPServer(bindIP string, port int, handler http.Handler) (*zaphttpserver.Server, error) {
	tlsCfg, err := resolveS3ZapHTTPTLS()
	if err != nil {
		return nil, err
	}
	addr := util.JoinHostPort(bindIP, port)
	return zaphttpserver.Listen(zaphttpserver.Config{
		Addr:      addr,
		TLSConfig: tlsCfg,
		Handler:   handler,
	})
}
