package testdb

import (
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// ChildEnv shares only the disposable schema created by AssetOpener. Never
// pass a configured production or administrative DSN to a fault-injection worker.
func ChildEnv(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var dsn string
	switch d := db.Dialector.(type) {
	case *mysql.Dialector:
		dsn = d.DSN
	case *postgres.Dialector:
		dsn = d.DSN
	case *sqlite.Dialector:
		dsn = d.DSN
	case sqlite.Dialector:
		dsn = d.DSN
	default:
		t.Fatal("unsupported restart database")
	}
	if db.Dialector.Name() != "sqlite" && !strings.Contains(dsn, "apimeter_asset_test_") {
		t.Fatal("expected an isolated test database")
	}
	return append(os.Environ(), "FINANCE_TEST_DSN="+dsn, "FINANCE_TEST_DRIVER="+db.Dialector.Name())
}

func OpenChild(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("FINANCE_TEST_DSN")
	var d gorm.Dialector
	switch os.Getenv("FINANCE_TEST_DRIVER") {
	case "sqlite":
		d = sqlite.Open(dsn)
	case "mysql":
		d = mysql.Open(dsn)
	case "postgres":
		d = postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true})
	default:
		t.Fatal("missing test fixture")
	}
	if dsn == "" || d.Name() != "sqlite" && !strings.Contains(dsn, "apimeter_asset_test_") {
		t.Fatal("invalid restart fixture")
	}
	db, err := gorm.Open(d, &gorm.Config{PrepareStmt: true})
	if err != nil {
		t.Fatal(err)
	}
	common.SetDatabaseTypes(d.Name(), d.Name())
	return db
}
