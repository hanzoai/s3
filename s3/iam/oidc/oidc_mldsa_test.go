package oidc

import (
	"context"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"
	"hanzo.ai/authz"
)

var testB64 = base64.RawURLEncoding

// pqProvider stands up an issuer that publishes keys and an OIDC provider bound
// to it. The returned issuer is the iss value tokens must carry.
func pqProvider(t *testing.T, keys []map[string]any) (*OIDCProvider, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(srv.Close)
	p := NewOIDCProvider("pq")
	require.NoError(t, p.Initialize(&OIDCConfig{Issuer: srv.URL, ClientID: "client", JWKSUri: srv.URL + "/jwks"}))
	return p, srv.URL
}

func pqKey(t *testing.T) *mldsa.PrivateKey {
	t.Helper()
	sk, err := authz.GenerateKey()
	require.NoError(t, err)
	return sk
}

func akpEntry(kid string, pk *mldsa.PublicKey) map[string]any {
	j := authz.PublicJWK(kid, pk)
	return map[string]any{"kty": j.Kty, "alg": j.Alg, "use": j.Use, "kid": j.Kid, "pub": j.Pub}
}

func pqClaims(iss string) jwt.MapClaims {
	return jwt.MapClaims{"iss": iss, "aud": "client", "sub": "u-1", "exp": time.Now().Add(time.Hour).Unix()}
}

// signPQ is the one fixture signer: pure ML-DSA-65 under the JOSE header
// {"alg":"ML-DSA-65","kid":kid,"typ":"JWT"}; an empty kid omits it.
func signPQ(t *testing.T, sk *mldsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	s, err := tok.SignedString(sk)
	require.NoError(t, err)
	return s
}

func TestOIDCProviderMLDSA65Accepted(t *testing.T) {
	sk := pqKey(t)
	p, iss := pqProvider(t, []map[string]any{akpEntry("pq-1", sk.PublicKey())})

	tok := signPQ(t, sk, "pq-1", pqClaims(iss))
	require.Greater(t, len(tok), 4096, "an ML-DSA-65 token is past a 4096-byte header buffer")
	claims, err := p.ValidateToken(context.Background(), tok)
	require.NoError(t, err)
	require.Equal(t, "u-1", claims.Subject)
	require.Equal(t, iss, claims.Issuer)
}

func TestOIDCProviderMLDSA65ForgeriesRefused(t *testing.T) {
	sk := pqKey(t)
	p, iss := pqProvider(t, []map[string]any{akpEntry("pq-1", sk.PublicKey())})
	good := signPQ(t, sk, "pq-1", pqClaims(iss))
	parts := strings.Split(good, ".")
	sig, err := testB64.DecodeString(parts[2])
	require.NoError(t, err)
	ctxSig, err := sk.Sign(nil, []byte(parts[0]+"."+parts[1]), &mldsa.Options{Context: "x"})
	require.NoError(t, err)
	forged, _ := json.Marshal(jwt.MapClaims{"iss": iss, "aud": "client", "sub": "root", "exp": time.Now().Add(time.Hour).Unix()})
	hdr := func(alg, kid string) string {
		return testB64.EncodeToString([]byte(`{"alg":"` + alg + `","kid":"` + kid + `","typ":"JWT"}`))
	}
	cases := map[string]string{
		"wrong key":         signPQ(t, pqKey(t), "pq-1", pqClaims(iss)),
		"tampered payload":  parts[0] + "." + testB64.EncodeToString(forged) + "." + parts[2],
		"short signature":   parts[0] + "." + parts[1] + "." + testB64.EncodeToString(sig[:len(sig)-1]),
		"long signature":    parts[0] + "." + parts[1] + "." + testB64.EncodeToString(append(append([]byte{}, sig...), 0)),
		"empty signature":   parts[0] + "." + parts[1] + ".",
		"context signature": parts[0] + "." + parts[1] + "." + testB64.EncodeToString(ctxSig),
		"retired alg name":  hdr("MLDSA65", "pq-1") + "." + parts[1] + "." + parts[2],
		"alg none":          hdr("none", "pq-1") + "." + parts[1] + ".",
		"alg HS256":         hdr("HS256", "pq-1") + "." + parts[1] + "." + parts[2],
		"alg 44":            hdr("ML-DSA-44", "pq-1") + "." + parts[1] + "." + parts[2],
		"no kid":            signPQ(t, sk, "", pqClaims(iss)),
		"empty kid":         hdr("ML-DSA-65", "") + "." + parts[1] + "." + parts[2],
		"unknown kid":       signPQ(t, sk, "pq-9", pqClaims(iss)),
		"wrong issuer":      signPQ(t, sk, "pq-1", pqClaims("https://evil.example")),
	}
	for name, tok := range cases {
		if _, err := p.ValidateToken(context.Background(), tok); err == nil {
			t.Errorf("%s: token accepted", name)
		}
	}
	_, err = p.ValidateToken(context.Background(), good)
	require.NoError(t, err, "control")
}

// A JWK is a verification key only when it is an AKP key whose alg is exactly
// ML-DSA-65 and whose pub is a well-formed 1952-byte key; the rest of the set
// still verifies.
func TestOIDCProviderMLDSA65JWKMutationsResolveNoKey(t *testing.T) {
	sk := pqKey(t)
	good := akpEntry("good", sk.PublicKey())
	pub := good["pub"].(string)
	entry := func(kid string, mut func(m map[string]any)) map[string]any {
		m := map[string]any{}
		for k, v := range good {
			m[k] = v
		}
		m["kid"] = kid
		mut(m)
		return m
	}
	bad := map[string]func(m map[string]any){
		"alg missing":  func(m map[string]any) { delete(m, "alg") },
		"alg old name": func(m map[string]any) { m["alg"] = "MLDSA65" },
		"alg 44":       func(m map[string]any) { m["alg"] = "ML-DSA-44" },
		"use enc":      func(m map[string]any) { m["use"] = "enc" },
		"kty OKP":      func(m map[string]any) { m["kty"] = "OKP" },
		"kty MLDSA x":  func(m map[string]any) { m["kty"] = "MLDSA"; m["x"] = pub; delete(m, "pub") },
		"pub short":    func(m map[string]any) { m["pub"] = pub[:len(pub)-4] },
		"pub padded":   func(m map[string]any) { m["pub"] = pub + "=" },
		"pub empty":    func(m map[string]any) { m["pub"] = "" },
	}
	keys := []map[string]any{good}
	for name, mut := range bad {
		keys = append(keys, entry(name, mut))
	}
	p, iss := pqProvider(t, keys)
	_, err := p.ValidateToken(context.Background(), signPQ(t, sk, "good", pqClaims(iss)))
	require.NoError(t, err, "good key")
	for name := range bad {
		if _, err := p.ValidateToken(context.Background(), signPQ(t, sk, name, pqClaims(iss))); err == nil {
			t.Errorf("%s: resolved to a verification key", name)
		}
	}
}

// An issuer that publishes an ML-DSA-65 key is a post-quantum issuer: a classical
// token is refused even when it is correctly signed by an RSA or EC key that sits
// in the very set the provider fetched, under the kid that names it.
func TestOIDCProviderPQIssuerRefusesClassicalTokens(t *testing.T) {
	sk := pqKey(t)
	rsaPriv, rsaPub := generateTestKeys(t)
	ecPriv, ecPub := generateTestECKeys(t)
	x, y := encodeECPublicKey(t, ecPub)
	p, iss := pqProvider(t, []map[string]any{
		akpEntry("pq-1", sk.PublicKey()),
		{"kty": "RSA", "kid": "rsa-1", "use": "sig", "alg": "RS256", "n": encodePublicKey(t, rsaPub), "e": "AQAB"},
		{"kty": "EC", "kid": "ec-1", "use": "sig", "alg": "ES256", "crv": "P-256", "x": x, "y": y},
	})

	_, err := p.ValidateToken(context.Background(), signPQ(t, sk, "pq-1", pqClaims(iss)))
	require.NoError(t, err, "ML-DSA-65 control")

	classical := map[string]string{}
	for _, kid := range []string{"rsa-1", "pq-1"} {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, pqClaims(iss))
		tok.Header["kid"] = kid
		s, err := tok.SignedString(rsaPriv)
		require.NoError(t, err)
		classical["RS256 under "+kid] = s
	}
	for _, kid := range []string{"ec-1", "pq-1"} {
		tok := jwt.NewWithClaims(jwt.SigningMethodES256, pqClaims(iss))
		tok.Header["kid"] = kid
		s, err := tok.SignedString(ecPriv)
		require.NoError(t, err)
		classical["ES256 under "+kid] = s
	}
	// An ML-DSA-65 token never verifies under the RSA or EC key either.
	classical["ML-DSA-65 under rsa-1"] = signPQ(t, sk, "rsa-1", pqClaims(iss))
	classical["ML-DSA-65 under ec-1"] = signPQ(t, sk, "ec-1", pqClaims(iss))
	for name, tok := range classical {
		if _, err := p.ValidateToken(context.Background(), tok); err == nil {
			t.Errorf("%s: token accepted", name)
		}
	}
}
