package client

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Trendyol/go-dcp-sql/config"
)

type stubDriver struct {
	openErr error
	pingErr error
}

func (d *stubDriver) Open(_ string) (driver.Conn, error) {
	if d.openErr != nil {
		return nil, d.openErr
	}
	return &stubConn{drv: d}, nil
}

type stubConn struct{ drv *stubDriver }

func (*stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*stubConn) Close() error                        { return nil }
func (*stubConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *stubConn) Ping(context.Context) error        { return c.drv.pingErr }

var testDrv = &stubDriver{}

func init() {
	sql.Register("dcpsql_client_test", testDrv)
}

func TestBuildDSNAllDialects(t *testing.T) {
	// Explicit DSN returned verbatim.
	explicit, err := BuildDSN(config.SQL{DSN: "custom://dsn"})
	if err != nil || explicit != "custom://dsn" {
		t.Fatalf("unexpected explicit DSN: %q %v", explicit, err)
	}

	// Postgres escapes quotes and backslashes cleanly.
	pg, err := BuildDSN(config.SQL{
		DriverName:     "postgres",
		Host:           "db.local",
		Port:           5432,
		User:           "app'user",
		Password:       `p'a\ss`,
		DBName:         "my db",
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pg, `password='p\'a\\ss'`) || !strings.Contains(pg, `sslmode='disable'`) || !strings.Contains(pg, `connect_timeout=5`) {
		t.Fatalf("unexpected postgres DSN: %s", pg)
	}

	// MySQL with TLS and timeout.
	my, err := BuildDSN(config.SQL{
		DriverName:     "mysql",
		Host:           "127.0.0.1",
		Port:           3306,
		User:           "root",
		Password:       "pw",
		DBName:         "shop",
		SslMode:        "true",
		ConnectTimeout: 3 * time.Second,
	})
	if err != nil || !strings.HasPrefix(my, "root:pw@tcp(127.0.0.1:3306)/shop?") || !strings.Contains(my, "tls=true") {
		t.Fatalf("unexpected mysql DSN: %q %v", my, err)
	}

	// SQL Server URL-encodes user/pass.
	ms, err := BuildDSN(config.SQL{
		DriverName:     "sqlserver",
		Host:           "mssql.local",
		Port:           1433,
		User:           "sa",
		Password:       "p@ss",
		DBName:         "app",
		SslMode:        "true",
		ConnectTimeout: 4 * time.Second,
	})
	if err != nil || !strings.HasPrefix(ms, "sqlserver://sa:p%40ss@mssql.local:1433?") || !strings.Contains(ms, "database=app") {
		t.Fatalf("unexpected sqlserver DSN: %q %v", ms, err)
	}

	// SQLite returns DBName directly.
	lite, err := BuildDSN(config.SQL{DriverName: "sqlite3", DBName: ":memory:"})
	if err != nil || lite != ":memory:" {
		t.Fatalf("unexpected sqlite DSN: %q %v", lite, err)
	}
	if _, err := BuildDSN(config.SQL{DriverName: "sqlite3"}); err == nil {
		t.Fatal("expected error for empty sqlite dbName")
	}
	if _, err := BuildDSN(config.SQL{Dialect: "oracle"}); err == nil {
		t.Fatal("expected error for unsupported dialect")
	}
}

func TestNewSQLClientAndPing(t *testing.T) {
	if _, err := NewSQLClient(config.SQL{}); err == nil {
		t.Fatal("expected error for empty driverName")
	}
	if _, err := NewSQLClient(config.SQL{DriverName: "nonexistent_driver_xyz", Host: "h", Port: 1, DBName: "d"}); err == nil {
		t.Fatal("expected error for unknown driver")
	}
	ConfigurePool(nil, config.SQL{})

	testDrv.openErr = nil
	testDrv.pingErr = nil
	db, err := NewSQLClient(config.SQL{
		DriverName:      "dcpsql_client_test",
		Host:            "localhost",
		Port:            5432,
		DBName:          "d",
		MaxOpenConns:    10,
		MaxIdleConns:    4,
		ConnMaxLifetime: time.Minute,
		ConnMaxIdleTime: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	if err := Ping(context.Background(), db, time.Second); err != nil {
		t.Fatalf("expected ping ok, got %v", err)
	}
	if err := Ping(context.Background(), nil, time.Second); err == nil {
		t.Fatal("expected error for nil db")
	}

	testDrv.pingErr = errors.New("dial postgres://u:TOPSECRET@db:5432/x refused")
	err = Ping(nil, db, time.Second) //nolint:staticcheck // SA1012: intentionally exercises nil ctx guard
	if err == nil || strings.Contains(err.Error(), "TOPSECRET") {
		t.Fatalf("expected sanitized ping error, got %v", err)
	}
	testDrv.pingErr = nil
}
