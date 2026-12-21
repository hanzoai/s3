package oidc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

func TestOIDCProvider_MLDSA65_ValidateAndAuthenticate(t *testing.T) {
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatalf("authz.GenerateKey: %v", err)
	}
	pubB64 := base64.RawURLEncoding.EncodeToString(sk.PublicKey().Bytes())

	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{
					"kty": authz.KtyAKP,
					"kid": "hanzo-mldsa65-akp",
					"use": "sig",
					"alg": authz.AlgMLDSA65,
					"pub": pubB64,
				},
				{
					"kty": "MLDSA",
					"kid": "hanzo-mldsa65-legacy",
					"use": "sig",
					"alg": authz.AlgMLDSA65,
					"x":   pubB64,
				},
			},
		})
	}))
	defer jwksSrv.Close()

	provider := NewOIDCProvider("hanzo-pq")
	if err := provider.Initialize(&OIDCConfig{
		Issuer:   "https://hanzo.id",
		ClientID: "hanzo-s3",
		JWKSUri:  jwksSrv.URL,
	}); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	sign := func(kid string, sub string, signingKey any) string {
		tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, jwt.MapClaims{
			"iss":   "https://hanzo.id",
			"aud":   "hanzo-s3",
			"sub":   sub,
			"email": "alice@hanzo.ai",
			"name":  "Alice PQ",
			"exp":   time.Now().Add(time.Hour).Unix(),
			"iat":   time.Now().Unix(),
		})
		tok.Header["kid"] = kid
		raw, err := tok.SignedString(signingKey)
		if err != nil {
			t.Fatalf("SignedString(%s): %v", kid, err)
		}
		return raw
	}

	// 1. RFC 9864 AKP JWK verifies end-to-end.
	id, err := provider.Authenticate(context.Background(), sign("hanzo-mldsa65-akp", "hanzo/alice", sk))
	if err != nil {
		t.Fatalf("Authenticate(AKP MLDSA65): %v", err)
	}
	if id.UserID != "hanzo/alice" || id.Email != "alice@hanzo.ai" {
		t.Fatalf("unexpected identity: %+v", id)
	}

	// 2. Legacy MLDSA JWK ("x") verifies end-to-end.
	claims, err := provider.ValidateToken(context.Background(), sign("hanzo-mldsa65-legacy", "hanzo/bob", sk))
	if err != nil {
		t.Fatalf("ValidateToken(MLDSA legacy): %v", err)
	}
	if claims.Subject != "hanzo/bob" {
		t.Fatalf("subject = %q, want hanzo/bob", claims.Subject)
	}

	// 3. Token signed with a different ML-DSA-65 key MUST fail closed.
	otherSK, err := authz.GenerateKey()
	if err != nil {
		t.Fatalf("authz.GenerateKey(other): %v", err)
	}
	if _, err := provider.ValidateToken(context.Background(), sign("hanzo-mldsa65-akp", "hanzo/mallory", otherSK)); err == nil {
		t.Fatal("ValidateToken accepted MLDSA65 token signed by untrusted key")
	}
}
