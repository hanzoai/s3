package sts

import (
	"encoding/base64"
	"testing"
)

// The issuer is read from an unverified token only to route it to a provider.
// golang-jwt refuses to parse a token whose alg is not registered, so the routing
// step turns every Hanzo IAM token away unless ML-DSA-65 is registered by the
// packages this one links. The signature is not checked here, so none is made.
func TestExtractIssuerFromJWTReadsMLDSA65Tokens(t *testing.T) {
	b64 := base64.RawURLEncoding.EncodeToString
	signed := b64([]byte(`{"alg":"ML-DSA-65","kid":"pq-1","typ":"JWT"}`)) + "." +
		b64([]byte(`{"iss":"https://hanzo.id","sub":"u"}`)) + "." + b64(make([]byte, 3309))
	got, err := (&STSService{}).extractIssuerFromJWT(signed)
	if err != nil || got != "https://hanzo.id" {
		t.Fatalf("extractIssuerFromJWT = %q, %v", got, err)
	}
}
