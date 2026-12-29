// Copyright (C) 2026, Hanzo AI Inc. All rights reserved.
// See the file LICENSE for licensing terms.

package s3api

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net/http"
	"net/url"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/s3api/s3_constants"
	"hanzo.ai/s3/s3/s3api/s3err"
	"hanzo.ai/s3/s3/wdclient"
)

// FilerClient exposes the S3ApiServer's shared FilerClient (with vidMap cache)
// so the native ZAP object service (:18901) shares volume location caching with
// the HTTP S3 gateway (:9000).
func (s3a *S3ApiServer) FilerClient() *wdclient.FilerClient {
	return s3a.filerClient
}

// ReaderCache exposes the S3ApiServer's shared chunk ReaderCache so ZAP and
// HTTP S3 reads share prefetched volume chunk buffers.
func (s3a *S3ApiServer) ReaderCache() *filer.ReaderCache {
	return s3a.readerCache
}

// LockClient exposes the S3ApiServer's ring-synchronized LockClient so the
// native ZAP object service (:18901) resolves the exact same per-key LockRing
// owner as the HTTP S3 gateway (:9000) and ObjectTransaction.
func (s3a *S3ApiServer) LockClient() *cluster.LockClient {
	return s3a.objectWriteLockClient
}

// resolveZAPIdentity authenticates a ZAP capability's S3 credentials against
// S3ApiServer's IAM subsystem using constant-time secret comparison.
func (s3a *S3ApiServer) resolveZAPIdentity(accessKey, secretKey string) (*Identity, bool, error) {
	if s3a.iam == nil || !s3a.iam.isEnabled() {
		return nil, false, nil
	}
	if accessKey == "" && secretKey == "" {
		if anon, ok := s3a.iam.LookupAnonymous(); ok {
			return anon, true, nil
		}
		return nil, true, fmt.Errorf("missing credentials")
	}
	if accessKey == "" || secretKey == "" {
		return nil, true, fmt.Errorf("incomplete credentials")
	}
	identity, cred, found := s3a.iam.LookupByAccessKey(accessKey)
	if !found || cred == nil || identity == nil {
		return nil, true, fmt.Errorf("invalid access key")
	}
	if subtle.ConstantTimeCompare([]byte(cred.SecretKey), []byte(secretKey)) != 1 {
		return nil, true, fmt.Errorf("invalid secret key")
	}
	if identity.Disabled {
		return nil, true, fmt.Errorf("identity is disabled")
	}
	if cred.isCredentialExpired() {
		return nil, true, fmt.Errorf("credential expired")
	}
	if cred.Status == "Inactive" {
		return nil, true, fmt.Errorf("credential is inactive")
	}
	return identity, true, nil
}

func syntheticZAPRequest(ctx context.Context, bucket, key, sessionToken string) *http.Request {
	if ctx == nil {
		ctx = context.Background()
	}
	path := "/"
	if bucket != "" {
		path = "/" + bucket
		if key != "" {
			path += "/" + key
		}
	}
	// ZAP supplies a literal object name. Parsing it as a URL can lose part
	// of the key or leave IAM without a request. This adapter is local only.
	const host = "zap.local"
	req := (&http.Request{
		Method:     http.MethodGet,
		URL:        &url.URL{Scheme: "http", Host: host, Path: path},
		Host:       host,
		Header:     make(http.Header),
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
	}).WithContext(ctx)
	if sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", sessionToken)
	}
	return req
}

// AuthorizeCredentials enforces the exact same IAM + per-bucket policy rules as
// the HTTP S3 gateway (:9000) for a native ZAP RPC carrying AccessKey/SecretKey
// credentials.
func (s3a *S3ApiServer) AuthorizeCredentials(ctx context.Context, accessKey, secretKey, sessionToken, action, bucket, key string) error {
	identity, enabled, err := s3a.resolveZAPIdentity(accessKey, secretKey)
	if !enabled {
		return nil
	}

	req := syntheticZAPRequest(ctx, bucket, key, sessionToken)

	// ListBuckets (global, bucket == ""): require a valid identity; per-bucket
	// visibility is filtered afterwards via CanListBucketCredentials.
	if action == s3_constants.ACTION_LIST && bucket == "" {
		if err != nil || identity == nil {
			return fmt.Errorf("access denied")
		}
		if identity.Name == s3_constants.AccountAnonymousId && !identity.hasListAction() {
			return fmt.Errorf("access denied")
		}
		return nil
	}

	// Evaluate bucket policy first (matching s3api auth_credentials.go: explicit
	// Deny overrides everything; explicit Allow supports public/cross-account
	// bucket policies even when no credentials were supplied).
	if s3a.iam.policyEngine != nil && bucket != "" {
		principal := buildPrincipalARN(identity, req)
		var claims map[string]interface{}
		if identity != nil {
			claims = identity.Claims
		}
		policyObject := key
		if action == s3_constants.ACTION_LIST {
			policyObject = ""
		}
		allowed, evaluated, polErr := s3a.iam.policyEngine.EvaluatePolicy(bucket, policyObject, action, principal, req, claims, nil)
		if polErr != nil {
			return fmt.Errorf("access denied: policy evaluation error")
		}
		if evaluated {
			if allowed {
				return nil
			}
			return fmt.Errorf("access denied by bucket policy")
		}
	}

	if err != nil || identity == nil {
		return fmt.Errorf("access denied")
	}

	if code := s3a.iam.VerifyActionPermission(req, identity, Action(action), bucket, key); code != s3err.ErrNone {
		return fmt.Errorf("access denied for action %s on %s/%s", action, bucket, key)
	}
	return nil
}

// CanListBucketCredentials reports whether the caller identified by credentials
// is allowed to see bucket in a ListBuckets response.
func (s3a *S3ApiServer) CanListBucketCredentials(ctx context.Context, accessKey, secretKey, sessionToken, bucket string) bool {
	identity, enabled, err := s3a.resolveZAPIdentity(accessKey, secretKey)
	if !enabled {
		return true
	}
	if err != nil || identity == nil {
		return false
	}
	req := syntheticZAPRequest(ctx, bucket, "", sessionToken)
	if s3a.iam.policyEngine != nil {
		principal := buildPrincipalARN(identity, req)
		allowed, evaluated, polErr := s3a.iam.policyEngine.EvaluatePolicy(bucket, "", s3_constants.ACTION_LIST, principal, req, identity.Claims, nil)
		if polErr == nil && evaluated {
			return allowed
		}
	}
	return s3a.iam.VerifyActionPermission(req, identity, s3_constants.ACTION_LIST, bucket, "") == s3err.ErrNone
}
