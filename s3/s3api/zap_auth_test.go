// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package s3api

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/s3api/s3err"
)

func TestSyntheticZAPRequestPreservesObjectName(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, tc := range []struct{ bucket, key, path string }{
		{"", "", "/"},
		{"reports", "", "/reports"},
		{"reports", "2026/100% complete", "/reports/2026/100% complete"},
		{"reports", "a%2Fb", "/reports/a%2Fb"},
		{"reports", "a?b#c", "/reports/a?b#c"},
		{"reports", "世界//file", "/reports/世界//file"},
	} {
		r := syntheticZAPRequest(ctx, tc.bucket, tc.key, "")
		if r == nil || r.URL == nil {
			t.Errorf("no request for %q", tc.path)
			continue
		}
		if r.Method != http.MethodGet || r.Host != "zap.local" || r.URL.Host != r.Host || r.Context() != ctx {
			t.Fatal("lost policy request metadata")
		}
		if r.URL.Path != tc.path || r.URL.RawQuery != "" || r.URL.Fragment != "" {
			t.Errorf("policy URL %v, want literal path %q", r.URL, tc.path)
		}
		decoded, err := url.PathUnescape(r.URL.EscapedPath())
		if err != nil || decoded != tc.path {
			t.Errorf("path did not round trip: %v %v", decoded, err)
		}
	}
}

func TestZAPRequestKeepsSessionSeparate(t *testing.T) {
	r := syntheticZAPRequest(nil, "reports", "100% complete", "session")
	if r == nil || r.URL == nil || r.Header.Get("X-Amz-Security-Token") != "session" || r.URL.RawQuery != "" {
		t.Fatal("missing session header or unexpected query")
	}
}

func TestZAPObjectPolicyChecks(t *testing.T) {
	identity := &Identity{Name: "reader", Actions: []Action{s3_constants.ACTION_READ}, Credentials: []*Credential{{AccessKey: "fixture", SecretKey: "fixture-value"}}}
	iam := &IdentityAccessManagement{isAuthEnabled: true, accessKeyIdent: map[string]*Identity{"fixture": identity}}
	server := &S3ApiServer{iam: iam}
	for _, name := range []string{"ordinary", "archive/100% complete", "a?b#c"} {
		for _, action := range []string{s3_constants.ACTION_READ, s3_constants.ACTION_WRITE} {
			err := server.AuthorizeCredentials(context.Background(), "fixture", "fixture-value", "", action, "reports", name)
			if (err == nil) != (action == s3_constants.ACTION_READ) {
				t.Fatalf("unexpected authorization result for %s on %q", action, name)
			}
		}
	}
	for _, r := range []*http.Request{nil, {Header: make(http.Header)}} {
		if code := iam.VerifyActionPermission(r, identity, s3_constants.ACTION_READ, "reports", "object"); code != s3err.ErrAccessDenied {
			t.Error("a missing policy request or URL must fail closed")
		}
	}
}
