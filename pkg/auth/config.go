// Copyright © 2026 Hanzo AI. MIT License.

// The credential policy, from tasksd's own environment.
//
// The CHECK itself — keys, issuer, audience, the header contract — is
// hanzoai/authz/edge. This file is only the part that is genuinely tasksd's: which
// environment variables the values come from.
//
// A reader used to live here, and it had two defects a shared one does not: it
// verified against EVERY key in the published set rather than the one the token's
// `kid` named, so a token naming key A was accepted on a signature from key B; and
// its issuer comparison was conditional on the configured issuer being non-empty, so
// an unset TASKSD_JWT_ISSUER accepted tokens from anyone instead of failing closed.
package auth

import (
	"slices"
	"strings"
	"time"

	"hanzo.ai/authz/edge"
)

// JWTConfig configures the validator. An empty JWKSURL disables JWT validation, and
// RequireIdentity then refuses every request when require is set.
type JWTConfig struct {
	JWKSURL string // e.g. https://hanzo.ai/v1/iam/.well-known/jwks

	// Issuer is the primary trusted issuer, e.g. https://hanzo.ai. It is widened by
	// Issuers for a deployment that fronts more than one brand, and by the platform's
	// other spelling when it is one of the platform's; an empty result refuses every
	// token rather than silently disabling the check.
	Issuer string

	// Issuers are ADDITIONAL trusted issuers beyond Issuer — the white-label brands
	// this tasksd accepts tokens from, each of which signs its own.
	Issuers []string

	Audience string        // optional; "" → audience check skipped
	TTL      time.Duration // JWKS cache TTL; 0 → the edge's default
}

// NewValidator returns nil when cfg names no JWKS URL (JWT disabled).
//
// The audience is optional here and that is deliberate, not an oversight: IAM sets
// `aud` per RFC 8707 to the requesting CLIENT, so it names who asked for the token
// rather than who may accept it. tasksd is not a client id, so it pins the issuer and
// the signing keys and lets any first-party client's token through.
func NewValidator(cfg JWTConfig) *edge.Verifier {
	if cfg.JWKSURL == "" {
		return nil
	}
	var audiences []string
	if cfg.Audience != "" {
		audiences = []string{cfg.Audience}
	}
	issuers := make([]string, 0, 1+len(cfg.Issuers))
	for _, iss := range append([]string{cfg.Issuer}, cfg.Issuers...) {
		// An empty entry is dropped, not trusted: splitting an unset
		// TASKSD_WHITELABEL_ISSUERS yields one empty string, and an empty issuer would
		// match a token that carries none.
		if iss = strings.TrimSpace(iss); iss == "" {
			continue
		}
		if !slices.Contains(issuers, iss) {
			issuers = append(issuers, iss)
		}
	}
	// While the platform's issuer moves from hanzo.id to hanzo.ai, trusting either
	// spelling trusts both, each matched exactly. An organization's own issuer,
	// https://hanzo.ai/<org>, is neither of them and widens nothing.
	if slices.ContainsFunc(issuers, func(iss string) bool { return slices.Contains(platformIssuers, iss) }) {
		for _, p := range platformIssuers {
			if !slices.Contains(issuers, p) {
				issuers = append(issuers, p)
			}
		}
	}
	return edge.NewVerifier(cfg.JWKSURL, issuers, audiences, cfg.TTL)
}

// platformIssuers are the two spellings of the platform's issuer.
var platformIssuers = []string{"https://hanzo.ai", "https://hanzo.id"}
