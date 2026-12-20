// Copyright © 2026 Hanzo AI. MIT License.

package auth

import (
	"crypto/mldsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"hanzo.ai/authz"
)

// issuerKeys publishes one ML-DSA-65 key under kid, or no key at all while empty is set.
type issuerKeys struct {
	srv   *httptest.Server
	empty atomic.Bool
	hits  atomic.Int32
}

func newIssuerKeys(t *testing.T, kid string, pk *mldsa.PublicKey) *issuerKeys {
	t.Helper()
	p := &issuerKeys{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.hits.Add(1)
		keys := []authz.JWK{authz.PublicJWK(kid, pk)}
		if p.empty.Load() {
			keys = []authz.JWK{}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func issuerToken(t *testing.T, sk *mldsa.PrivateKey, kid, iss string) string {
	t.Helper()
	c := iamClaims("hanzo", "u", "", "", time.Now().Add(time.Hour))
	c.Issuer = iss
	tok := jwt.NewWithClaims(authz.SigningMethodMLDSA65, c)
	tok.Header["kid"] = kid
	raw, err := tok.SignedString(sk)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestEitherPlatformIssuerTrustsBothAndNoOrgIssuerIs(t *testing.T) {
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := newIssuerKeys(t, "k1", sk.PublicKey())
	for _, configured := range []string{"https://hanzo.ai", "https://hanzo.id"} {
		v := NewValidator(JWTConfig{JWKSURL: keys.srv.URL, Issuer: configured, TTL: time.Minute})
		for _, iss := range []string{"https://hanzo.ai", "https://hanzo.id"} {
			if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", iss)); err != nil {
				t.Errorf("configured %s: iss %s was refused: %v", configured, iss, err)
			}
		}
		for _, iss := range []string{"", "https://hanzo.ai/acme", "https://hanzo.ai/", "https://hanzo.ai.evil.test", "http://hanzo.ai", "https://HANZO.AI"} {
			if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", iss)); err == nil {
				t.Errorf("configured %s: iss %q was trusted", configured, iss)
			}
		}
	}
}

func TestAnOrgIssuerWidensNothing(t *testing.T) {
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := newIssuerKeys(t, "k1", sk.PublicKey())
	v := NewValidator(JWTConfig{JWKSURL: keys.srv.URL, Issuer: "https://hanzo.ai/acme", TTL: time.Minute})
	if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", "https://hanzo.ai/acme")); err != nil {
		t.Errorf("the configured org issuer was refused: %v", err)
	}
	for _, iss := range []string{"https://hanzo.ai", "https://hanzo.id"} {
		if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", iss)); err == nil {
			t.Errorf("iss %s was trusted by a verifier configured for one org", iss)
		}
	}
}

func TestNoIssuerRefusesEveryToken(t *testing.T) {
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := newIssuerKeys(t, "k1", sk.PublicKey())
	v := NewValidator(JWTConfig{JWKSURL: keys.srv.URL, TTL: time.Minute})
	for _, iss := range []string{"", "https://hanzo.ai", "https://hanzo.id"} {
		if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", iss)); err == nil {
			t.Errorf("iss %q was trusted with no issuer configured", iss)
		}
	}
}

// An answer with no usable key is a failed read: the set held stays. The edge reads its
// keys at most once per ten seconds, so this waits one floor out.
func TestAnAnswerWithNoUsableKeyKeepsTheHeldSet(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the 10 s refetch floor")
	}
	sk, err := authz.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	keys := newIssuerKeys(t, "k1", sk.PublicKey())
	v := NewValidator(JWTConfig{JWKSURL: keys.srv.URL, Issuer: testIssuer, TTL: time.Millisecond})
	if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", testIssuer)); err != nil {
		t.Fatalf("control: %v", err)
	}

	keys.empty.Store(true)
	before := keys.hits.Load()
	time.Sleep(10*time.Second + 500*time.Millisecond)
	if _, err := v.VerifyRaw(issuerToken(t, sk, "k1", testIssuer)); err != nil {
		t.Fatalf("an answer with no usable key replaced the held set: %v", err)
	}
	if keys.hits.Load() == before {
		t.Fatal("the stale set was not fetched again, the test proves nothing")
	}
}
