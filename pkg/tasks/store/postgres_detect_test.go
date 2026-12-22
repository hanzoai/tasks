// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"database/sql"
	"testing"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/stdlib"
)

func TestPostgresDetectsHanzoPGXDriver(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://hanzo:test@127.0.0.1:5432/cloud")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	db := stdlib.OpenDB(*cfg)
	defer db.Close()
	if !postgres(db) {
		t.Fatalf("postgres(hanzoai/pgx/v5/stdlib) = false, want true")
	}
	_ = sql.Drivers()
}
