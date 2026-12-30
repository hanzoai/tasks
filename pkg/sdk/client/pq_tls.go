// Copyright © 2026 Hanzo AI. MIT License.

package client

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"lux.network/zap"
	zaptransport "zap-proto.io/go/transport"
)

const (
	zapScheme       = "zap://"
	zapPQScheme     = "zap+pq://"
	zapPurePQScheme = "zap+purepq://"
)

// ErrPlainZAPForbidden is returned fail-closed when a caller specifies plain
// `zap://` while Pure-PQ mTLS 1.3 is required.
var ErrPlainZAPForbidden = errors.New("hanzo/tasks: plain zap:// is forbidden when Pure-PQ TLS is required; use zap+pq://")

// EnvRequirePQ reports whether Pure-PQ mTLS 1.3 is required by environment
// policy (`HANZO_ZAP_REQUIRE_PQ` or `TASKSD_REQUIRE_PQ`).
func EnvRequirePQ() bool {
	for _, k := range []string{"HANZO_ZAP_REQUIRE_PQ", "TASKSD_REQUIRE_PQ"} {
		if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
			if b, err := strconv.ParseBool(raw); err == nil && b {
				return true
			}
		}
	}
	return false
}

// ParseZAPAddress normalizes a ZAP address with optional scheme prefix
// (`zap+purepq://`, `zap+pq://`, or `zap://`), returning the bare dial/listen
// target (host:port or unix socket path) and whether the address mandates
// Pure-PQ mTLS 1.3 fail-closed.
//
// Passing `zap://` when policyRequirePQ (or EnvRequirePQ()) is true fails
// closed with ErrPlainZAPForbidden.
func ParseZAPAddress(raw string, policyRequirePQ bool) (addr string, requirePQ bool, err error) {
	s := strings.TrimSpace(raw)
	low := strings.ToLower(s)
	requirePQ = policyRequirePQ || EnvRequirePQ()

	switch {
	case strings.HasPrefix(low, zapPurePQScheme):
		return strings.TrimSpace(s[len(zapPurePQScheme):]), true, nil
	case strings.HasPrefix(low, zapPQScheme):
		return strings.TrimSpace(s[len(zapPQScheme):]), true, nil
	case strings.HasPrefix(low, zapScheme):
		target := strings.TrimSpace(s[len(zapScheme):])
		if requirePQ && zap.Network(target) != "unix" {
			return "", true, fmt.Errorf("%w: %s", ErrPlainZAPForbidden, raw)
		}
		return target, false, nil
	default:
		return s, requirePQ, nil
	}
}

// enforcePurePQNextProtos clears ALPN NextProtos on Pure-PQ ZAP TLS configs so
// Pure Native Binary PQ ZAP runs directly over TLS 1.3 (ML-KEM-1024 + ML-DSA-65)
// without negotiating HTTP/2 ("h2") or legacy "zap-stream/1".
func enforcePurePQNextProtos(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		return nil
	}
	cfg.NextProtos = nil
	return cfg
}

// ResolveServerPQTLS returns the server-side Pure-PQ mTLS 1.3 *tls.Config
// (TLS 1.3 + FIPS 203 MLKEM1024 + FIPS 204 ML-DSA-65 leaf/CA, NextProtos: nil
// via zap-proto.io/go/transport) for addr.
//
// Unix domain sockets stay local kernel IPC (nil TLS). For TCP listeners:
//  1. If explicit != nil, enforces NativePQServerConfig fail-closed.
//  2. Otherwise auto-loads the canonical PQ bundle via
//     zaptransport.LoadDefaultPQTLSIfPresent() (/etc/hanzo/pq-zap-tls or
//     HANZO_PQ_TLS_DIR / HANZO_ZAP_TLS_*).
//  3. If no bundle exists and requirePQ (or EnvRequirePQ()) is set, fails
//     closed with zaptransport.ErrPurePQRequired.
func ResolveServerPQTLS(explicit *tls.Config, addr string, requirePQ bool) (*tls.Config, error) {
	if addr != "" && zap.Network(addr) == "unix" {
		return nil, nil
	}
	if explicit != nil {
		cfg, err := zaptransport.NativePQServerConfig(explicit)
		if err != nil {
			return nil, err
		}
		return enforcePurePQNextProtos(cfg), nil
	}
	cfg, present, err := zaptransport.LoadDefaultPQTLSIfPresent()
	if err != nil {
		return nil, fmt.Errorf("hanzo/tasks: load server Pure-PQ TLS: %w", err)
	}
	if present {
		pqCfg, err := zaptransport.NativePQServerConfig(cfg)
		if err != nil {
			return nil, err
		}
		return enforcePurePQNextProtos(pqCfg), nil
	}
	if requirePQ || EnvRequirePQ() {
		return nil, fmt.Errorf("hanzo/tasks: server Pure-PQ TLS bundle missing: %w", zaptransport.ErrPurePQRequired)
	}
	return nil, nil
}

// ResolveClientPQTLS returns the client-side Pure-PQ mTLS 1.3 *tls.Config
// (TLS 1.3 + FIPS 203 MLKEM1024 + FIPS 204 ML-DSA-65 leaf/CA, NextProtos: nil
// via zap-proto.io/go/transport) for addr.
//
// Unix domain sockets stay local kernel IPC (nil TLS). For TCP dialers:
//  1. If explicit != nil, enforces NativePQClientConfig fail-closed.
//  2. Otherwise auto-loads the canonical PQ bundle via
//     zaptransport.LoadDefaultPQTLSIfPresent() (/etc/hanzo/pq-zap-tls or
//     HANZO_PQ_TLS_DIR / HANZO_ZAP_TLS_*).
//  3. If no bundle exists and requirePQ (or EnvRequirePQ()) is set, fails
//     closed with zaptransport.ErrPurePQRequired.
func ResolveClientPQTLS(explicit *tls.Config, addr string, requirePQ bool) (*tls.Config, error) {
	if addr != "" && zap.Network(addr) == "unix" {
		return nil, nil
	}
	if explicit != nil {
		cfg, err := zaptransport.NativePQClientConfig(explicit)
		if err != nil {
			return nil, err
		}
		return enforcePurePQNextProtos(cfg), nil
	}
	cfg, present, err := zaptransport.LoadDefaultPQTLSIfPresent()
	if err != nil {
		return nil, fmt.Errorf("hanzo/tasks: load client Pure-PQ TLS: %w", err)
	}
	if present {
		pqCfg, err := zaptransport.NativePQClientConfig(cfg)
		if err != nil {
			return nil, err
		}
		return enforcePurePQNextProtos(pqCfg), nil
	}
	if requirePQ || EnvRequirePQ() {
		return nil, fmt.Errorf("hanzo/tasks: client Pure-PQ TLS bundle missing: %w", zaptransport.ErrPurePQRequired)
	}
	return nil, nil
}
