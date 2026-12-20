// Copyright © 2026 Hanzo AI. MIT License.

package auth

import (
	"crypto/mldsa"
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

func akpJWKS(t *testing.T, kid string, pk *mldsa.PublicKey) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []authz.JWK{authz.PublicJWK(kid, pk)}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mldsaToken(t *testing.T, sk *mldsa.PrivateKey, kid string) string {
	t.Helper()
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65,
		iamClaims("hanzo", "user-123", "z@hanzo.ai", "acme-app", time.Now().Add(time.Hour)))
	tok.Header["kid"] = kid
	raw, err := tok.SignedString(sk)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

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
	v := NewValidator(JWTConfig{JWKSURL: akpJWKS(t, "k1", sk.PublicKey()).URL, Issuer: testIssuer, TTL: time.Minute})
	claims, err := v.Verify(bearer(mldsaToken(t, sk, "k1")))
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
	v := NewValidator(JWTConfig{JWKSURL: akpJWKS(t, "k1", sk.PublicKey()).URL, Issuer: testIssuer, TTL: time.Minute})

	good := mldsaToken(t, sk, "k1")
	parts := strings.Split(good, ".")
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	retired := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"MLDSA65","kid":"k1","typ":"JWT"}`))
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"owner":"admin","iss":"https://hanzo.id","exp":4102444800}`))

	cases := map[string]string{
		"wrong key":        mldsaToken(t, other, "k1"),
		"tampered payload": parts[0] + "." + forged + "." + parts[2],
		"short signature":  parts[0] + "." + parts[1] + "." + base64.RawURLEncoding.EncodeToString(sig[:len(sig)-1]),
		"retired alg":      retired + "." + parts[1] + "." + parts[2],
		"no kid":           mldsaToken(t, sk, ""),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := v.Verify(bearer(raw)); err == nil {
				t.Fatal("token accepted")
			}
		})
	}
}
