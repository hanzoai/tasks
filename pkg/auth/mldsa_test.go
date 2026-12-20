// Copyright © 2026 Hanzo AI. MIT License.

package auth

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

func bearer(tok string) http.Header {
	h := http.Header{}
	h.Set(HeaderAuthorization, "Bearer "+tok)
	return h
}

func TestMLDSA65TokenVerifiesThroughPublishedAKPKey(t *testing.T) {
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	v := NewValidator(JWTConfig{JWKSURL: jwksServer(t, sk, "k1").URL, Issuer: testIssuer, TTL: time.Minute})
	tok := signedToken(t, sk, "k1", iamClaims("hanzo", "user-123", "z@hanzo.ai", "acme-app", time.Now().Add(time.Hour)))
	claims, err := v.Verify(bearer(tok))
	if err != nil {
		t.Fatalf("ML-DSA-65 token refused: %v", err)
	}
	if claims.Owner != "hanzo" {
		t.Fatalf("owner = %q", claims.Owner)
	}
}

func TestMLDSA65Refusals(t *testing.T) {
	sk, _ := authz.GenerateKey()
	other, _ := authz.GenerateKey()
	v := NewValidator(JWTConfig{JWKSURL: jwksServer(t, sk, "k1").URL, Issuer: testIssuer, TTL: time.Minute})
	claims := iamClaims("hanzo", "user-123", "z@hanzo.ai", "acme-app", time.Now().Add(time.Hour))

	good := signedToken(t, sk, "k1", claims)
	parts := strings.Split(good, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	retired := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"MLDSA65","kid":"k1","typ":"JWT"}`))
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"owner":"admin","iss":"https://hanzo.id","exp":4102444800}`))

	cases := map[string]string{
		"wrong key":        signedToken(t, other, "k1", claims),
		"tampered payload": parts[0] + "." + forged + "." + parts[2],
		"short signature":  parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(sig[:len(sig)-1]),
		"retired alg":      retired + "." + parts[1] + "." + parts[2],
		"no kid":           signedToken(t, sk, "", claims),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := v.Verify(bearer(raw)); err == nil {
				t.Fatal("token accepted")
			}
		})
	}
}

// RS256, ES256 and EdDSA tokens are refused even when the JWKS publishes the key
// that signed them: ML-DSA-65 is the only signature IAM issues.
func TestClassicalTokensAndKeysRefused(t *testing.T) {
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ek, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	cases := []struct {
		name   string
		method jwt.SigningMethod
		key    any
		jwk    map[string]any
	}{
		{"RS256", jwt.SigningMethodRS256, rk, map[string]any{"kty": "RSA", "alg": "RS256", "n": enc(rk.N.Bytes()), "e": "AQAB"}},
		{"ES256", jwt.SigningMethodES256, ek, map[string]any{"kty": "EC", "alg": "ES256", "crv": "P-256", "x": enc(ek.X.Bytes()), "y": enc(ek.Y.Bytes())}},
		{"EdDSA", jwt.SigningMethodEdDSA, edKey, map[string]any{"kty": "OKP", "alg": "EdDSA", "crv": "Ed25519", "x": enc(edPub)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.jwk["kid"], c.jwk["use"] = "k1", "sig"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{c.jwk}})
			}))
			defer srv.Close()
			v := NewValidator(JWTConfig{JWKSURL: srv.URL, Issuer: testIssuer, TTL: time.Minute})
			tok := jwt.NewWithClaims(c.method, iamClaims("hanzo", "user-123", "z@hanzo.ai", "acme-app", time.Now().Add(time.Hour)))
			tok.Header["kid"] = "k1"
			raw, err := tok.SignedString(c.key)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := v.Verify(bearer(raw)); err == nil {
				t.Fatalf("%s token accepted", c.name)
			}
		})
	}
}
