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
	"hanzo.ai/s3/s3/zapserver"
)

// DefaultS3ZapEdgePort is the canonical Pure-PQ native binary ZAP API listen
// port (:18902) used by Hanzo S3 when HANZO_PQ_TLS_DIR certificates exist.
const DefaultS3ZapEdgePort = zapserver.DefaultEdgePort

// s3TransportPolicy captures the resolved S3 gateway listener policy after
// combining CLI flags with S3_ZAP_EDGE_PORT / S3_ZAP_API_PORT (plus deprecated
// alias S3_ZAP_HTTP_PORT), HANZO_ZAP_REQUIRE_PQ (default true: Strict Pure-PQ),
// S3_ALLOW_PLAINTEXT_HTTP (default false), HANZO_ALLOW_HYBRID_CRYPTO (default
// false), and HANZO_ALLOW_LEGACY_CRYPTO (default false).
//
// Strict Pure-PQ is the default: plaintext S3 HTTP (:9000 / :8333) is DISABLED
// unless explicitly opted in via S3_ALLOW_PLAINTEXT_HTTP=true or
// HANZO_ZAP_REQUIRE_PQ=false. NIST P-256 remains strictly banned
// unconditionally under ALL crypto modes.
type s3TransportPolicy struct {
	ZapEdgePort        int
	ZapObjectPort      int
	DeprecatedEnvAlias string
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

var hasPQTLSBundleFn = zapserver.HasPQTLSBundle

// resolveZapEdgePort returns the Pure-PQ native binary ZAP API listen port
// from the CLI flag (-s3.zap-edge.port / -zap-edge.port), falling back to
// S3_ZAP_EDGE_PORT, S3_ZAP_API_PORT, deprecated alias S3_ZAP_HTTP_PORT, and
// finally defaulting to 18902 when HANZO_PQ_TLS_DIR certificates exist.
func (s3opt *S3Options) resolveZapEdgePort() (port int, deprecatedAlias string, err error) {
	if s3opt.zapEdgePort != nil && *s3opt.zapEdgePort != 0 {
		if *s3opt.zapEdgePort < 0 || *s3opt.zapEdgePort > 65535 {
			return 0, "", fmt.Errorf("invalid zap-edge.port %d: must be in [0, 65535]", *s3opt.zapEdgePort)
		}
		return *s3opt.zapEdgePort, "", nil
	}
	for _, envKey := range []string{"S3_ZAP_EDGE_PORT", "S3_ZAP_API_PORT", "S3_ZAP_HTTP_PORT"} {
		raw := strings.TrimSpace(os.Getenv(envKey))
		if raw == "" {
			continue
		}
		p, perr := strconv.Atoi(raw)
		if perr != nil || p < 0 || p > 65535 {
			return 0, "", fmt.Errorf("invalid %s %q: must be an integer in [0, 65535]", envKey, raw)
		}
		if envKey == "S3_ZAP_HTTP_PORT" {
			return p, envKey, nil
		}
		return p, "", nil
	}
	if hasPQTLSBundleFn() {
		return DefaultS3ZapEdgePort, "", nil
	}
	return 0, "", nil
}

// resolveS3TransportPolicy evaluates listener requirements and enforces
// fail-closed startup under the default Strict Pure-PQ policy
// (HANZO_ZAP_REQUIRE_PQ defaults to true; plaintext S3 HTTP is disabled unless
// S3_ALLOW_PLAINTEXT_HTTP=true or HANZO_ZAP_REQUIRE_PQ=false).
func resolveS3TransportPolicy(s3opt *S3Options) (s3TransportPolicy, error) {
	if s3opt == nil {
		return s3TransportPolicy{}, errors.New("s3 options are nil")
	}

	zapEdgePort, deprecatedAlias, err := s3opt.resolveZapEdgePort()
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
	cryptoPolicy := zapserver.ResolveCryptoPolicy()
	hasHTTPS := s3opt.tlsPrivateKey != nil && strings.TrimSpace(*s3opt.tlsPrivateKey) != ""
	portHttps := 0
	if s3opt.portHttps != nil {
		portHttps = *s3opt.portHttps
	}
	httpPort := 0
	if s3opt.port != nil {
		httpPort = *s3opt.port
	}

	if requirePQ && !allowPlaintext && zapEdgePort == 0 && zapObjectPort == 0 {
		return s3TransportPolicy{}, errors.New(
			"strict Pure-PQ is enabled by default (HANZO_ZAP_REQUIRE_PQ!=false) and requires -s3.zap-edge.port (or S3_ZAP_EDGE_PORT / S3_ZAP_API_PORT / HANZO_PQ_TLS_DIR) and/or -s3.zap.port to be configured; refusing to start with zero Pure-PQ ZAP listeners (set S3_ALLOW_PLAINTEXT_HTTP=true or HANZO_ZAP_REQUIRE_PQ=false to opt in to plaintext S3 HTTP)",
		)
	}

	wouldNormallyStartPlaintext := !hasHTTPS || portHttps > 0
	startPlaintextHTTP := wouldNormallyStartPlaintext && (!requirePQ || allowPlaintext)
	needMainPortListen := startPlaintextHTTP || (hasHTTPS && portHttps == 0)

	if zapEdgePort > 0 {
		if zapObjectPort > 0 && zapEdgePort == zapObjectPort {
			return s3TransportPolicy{}, fmt.Errorf("zap-edge.port (%d) cannot be the same as zap.port (%d)", zapEdgePort, zapObjectPort)
		}
		if needMainPortListen && httpPort > 0 && zapEdgePort == httpPort {
			return s3TransportPolicy{}, fmt.Errorf("zap-edge.port (%d) cannot be the same as s3 port (%d)", zapEdgePort, httpPort)
		}
		if hasHTTPS && portHttps > 0 && zapEdgePort == portHttps {
			return s3TransportPolicy{}, fmt.Errorf("zap-edge.port (%d) cannot be the same as s3 port.https (%d)", zapEdgePort, portHttps)
		}
	}

	return s3TransportPolicy{
		ZapEdgePort:        zapEdgePort,
		ZapObjectPort:      zapObjectPort,
		DeprecatedEnvAlias: deprecatedAlias,
		RequirePQ:          requirePQ,
		AllowPlaintextHTTP: allowPlaintext,
		AllowHybridCrypto:  cryptoPolicy.AllowHybrid,
		AllowLegacyCrypto:  cryptoPolicy.AllowLegacy,
		HasHTTPS:           hasHTTPS,
		StartPlaintextHTTP: startPlaintextHTTP,
		NeedMainPortListen: needMainPortListen,
	}, nil
}

// resolveS3ZapEdgeTLS loads the mTLS 1.3 TLS config for the native binary PQ
// ZAP S3 API listener governed by zapserver.ResolveCryptoPolicy() (Strict
// Pure-PQ by default; hybrid/legacy require explicit opt-in; NIST P-256 is
// banned unconditionally). It prefers grpc.s3 credentials in viper/security.toml
// (sharing identity material with -s3.zap.port=18901) when configured, and
// otherwise falls back to S3_ZAP_TLS_*, HANZO_ZAP_TLS_*, HANZO_PQ_TLS_DIR, and
// /etc/hanzo/pq-zap-tls.
func resolveS3ZapEdgeTLS() (*tls.Config, error) {
	policy := zapserver.ResolveCryptoPolicy()
	v := util.GetViper()
	if v != nil && (strings.TrimSpace(v.GetString("grpc.s3.cert")) != "" || strings.TrimSpace(v.GetString("grpc.s3.key")) != "") {
		if policy.StrictPurePQ() {
			return pb.MustPQServerTLSConfig(v, "grpc.s3")
		}
		return zapserver.LoadServerTLS(v.GetString("grpc.s3.cert"), v.GetString("grpc.s3.key"), v.GetString("grpc.ca"))
	}
	return zapserver.LoadServerTLS("", "", "")
}

func startS3ZapEdgeServer(bindIP string, port int, handler http.Handler) (*zapserver.Server, error) {
	tlsCfg, err := resolveS3ZapEdgeTLS()
	if err != nil {
		return nil, err
	}
	addr := util.JoinHostPort(bindIP, port)
	return zapserver.Listen(zapserver.Config{
		Addr:      addr,
		TLSConfig: tlsCfg,
		Handler:   handler,
	})
}
