// Copyright © 2026 Hanzo AI. MIT License.

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/hanzoai/pgx/v5"
	"github.com/hanzoai/pgx/v5/stdlib"
)

type stubPGDriver struct{ isPG bool }

func (stubPGDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }
func (d stubPGDriver) IsPostgres() bool               { return d.isPG }

type stubWrapDriver struct{ inner driver.Driver }

func (stubWrapDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }
func (d stubWrapDriver) Unwrap() driver.Driver          { return d.inner }

type stubConnector struct{ drv driver.Driver }

func (stubConnector) Connect(context.Context) (driver.Conn, error) { return nil, errors.New("unused") }
func (c stubConnector) Driver() driver.Driver                      { return c.drv }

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

func TestPostgresDetectsIsPostgresAndWrappedDriver(t *testing.T) {
	pgProxy := sql.OpenDB(stubConnector{drv: stubPGDriver{isPG: true}})
	defer pgProxy.Close()
	if !postgres(pgProxy) {
		t.Fatalf("postgres(IsPostgres()=true) = false, want true")
	}

	wrapped := sql.OpenDB(stubConnector{drv: stubWrapDriver{inner: stubPGDriver{isPG: true}}})
	defer wrapped.Close()
	if !postgres(wrapped) {
		t.Fatalf("postgres(wrapped IsPostgres()=true) = false, want true")
	}

	nonPG := sql.OpenDB(stubConnector{drv: stubPGDriver{isPG: false}})
	defer nonPG.Close()
	if postgres(nonPG) {
		t.Fatalf("postgres(IsPostgres()=false) = true, want false")
	}
}
