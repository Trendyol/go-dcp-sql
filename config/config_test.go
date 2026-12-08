package config

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"
)

func validConfig() *Connector {
	c := &Connector{
		SQL: SQL{
			Host:       "db.internal",
			Port:       5432,
			User:       "app",
			Password:   "secret",
			DBName:     "orders",
			DriverName: "postgres",
			CollectionTableMapping: []CollectionTableMapping{
				{
					Collection:      "_default",
					TableName:       "public.orders",
					KeyColumnName:   "id",
					ValueColumnName: "payload",
				},
			},
		},
	}
	c.ApplyDefaults()
	return c
}

func TestApplyDefaultsAndClone(t *testing.T) {
	var nilConn *Connector
	nilConn.ApplyDefaults()
	if nilConn.Clone() != nil {
		t.Fatal("expected nil clone")
	}

	c := validConfig()
	if c.SQL.SslMode != "disable" || c.SQL.BatchTickerDuration != time.Second ||
		*c.SQL.BatchCommitTickerDuration != 5*time.Second ||
		c.SQL.BatchSizeLimit != 1000 || c.SQL.ConcurrentRequest != 4 ||
		c.SQL.MaxOpenConns != 16 || c.SQL.MaxIdleConns != 8 ||
		c.SQL.MaxParamsPerQuery != defaultPostgresMaxParams ||
		!c.SQL.TransactionsEnabled() || !c.SQL.PingOnStartEnabled() ||
		c.Dcp.Dcp.Config.Priority != "high" {
		t.Fatalf("unexpected defaults: %+v prio=%q", c.SQL, c.Dcp.Dcp.Config.Priority)
	}

	// Explicit zero commit ticker, false bools, custom priority, and retry defaults are preserved.
	zero := time.Duration(0)
	off := false
	custom := &Connector{
		SQL: SQL{
			DriverName:                "mysql",
			Host:                      "127.0.0.1",
			Port:                      3306,
			DBName:                    "shop",
			BatchCommitTickerDuration: &zero,
			UseTransactions:           &off,
			PingOnStart:               &off,
			ConcurrentRequest:         12,
			Retry:                     Retry{Enabled: true},
		},
	}
	custom.Dcp.Dcp.Config.Priority = "low"
	custom.ApplyDefaults()
	if *custom.SQL.BatchCommitTickerDuration != 0 || custom.SQL.TransactionsEnabled() ||
		custom.SQL.PingOnStartEnabled() || custom.Dcp.Dcp.Config.Priority != "low" ||
		custom.SQL.MaxOpenConns != 24 || custom.SQL.MaxIdleConns != 12 ||
		custom.SQL.Retry.MaxRetries != 3 || custom.SQL.Retry.InitialInterval != 100*time.Millisecond ||
		custom.SQL.Retry.MaxInterval != 5*time.Second {
		t.Fatalf("explicit settings overwritten: %+v", custom.SQL)
	}

	// Clone isolates pointer & slice mutations.
	cp := c.Clone()
	cp.SQL.CollectionTableMapping[0].TableName = "other"
	*cp.SQL.BatchCommitTickerDuration = time.Minute
	*cp.SQL.UseTransactions = false
	*cp.SQL.PingOnStart = false
	if c.SQL.CollectionTableMapping[0].TableName != "public.orders" ||
		*c.SQL.BatchCommitTickerDuration != 5*time.Second ||
		!c.SQL.TransactionsEnabled() || !c.SQL.PingOnStartEnabled() {
		t.Fatal("Clone shared mutable fields with original")
	}
}

func TestResolveDialectAndParams(t *testing.T) {
	cases := []struct {
		explicit string
		driver   string
		want     string
		wantErr  bool
	}{
		{"", "postgres", DialectPostgres, false},
		{"", "pgx/v5", DialectPostgres, false},
		{"", "mysql", DialectMySQL, false},
		{"", "mariadb", DialectMySQL, false},
		{"", "sqlite3", DialectSQLite, false},
		{"", "sqlserver", DialectSQLServer, false},
		{"", "custom_otel_driver", DialectPostgres, false},
		{"mssql", "custom", DialectSQLServer, false},
		{"postgresql", "custom", DialectPostgres, false},
		{"mariadb", "custom", DialectMySQL, false},
		{"sqlite3", "custom", DialectSQLite, false},
		{"oracle", "custom", "", true},
	}
	for _, tc := range cases {
		got, err := ResolveDialect(tc.explicit, tc.driver)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ResolveDialect(%q,%q) err=%v wantErr=%v", tc.explicit, tc.driver, err, tc.wantErr)
		}
		if got != tc.want {
			t.Fatalf("ResolveDialect(%q,%q) = %q, want %q", tc.explicit, tc.driver, got, tc.want)
		}
	}
	if (SQL{Dialect: "bad"}).EffectiveDialect() != DialectPostgres {
		t.Fatal("expected EffectiveDialect fallback to postgres on invalid explicit dialect")
	}
	if DefaultMaxParamsForDialect(DialectSQLServer) != defaultSQLServerMaxParams ||
		DefaultMaxParamsForDialect(DialectSQLite) != defaultSQLiteMaxParams ||
		DefaultMaxParamsForDialect(DialectMySQL) != defaultMySQLMaxParams {
		t.Fatal("unexpected dialect max params")
	}
}

func TestParseBatchByteSizeLimit(t *testing.T) {
	valid := []struct {
		in   any
		want int64
	}{
		{1024, 1024},
		{int64(2048), 2048},
		{uint64(4096), 4096},
		{float64(8192), 8192},
		{"512", 512},
		{"100b", 100},
		{"2kb", 2048},
		{"4KiB", 4096},
		{"10mb", 10 << 20},
		{"1gb", 1 << 30},
	}
	for _, tc := range valid {
		got, err := ParseBatchByteSizeLimit(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseBatchByteSizeLimit(%v) = (%d, %v), want %d", tc.in, got, err, tc.want)
		}
	}

	invalid := []any{
		nil, 0, -5, int64(maxBatchByteSize + 1), uint64(math.MaxUint64),
		math.NaN(), math.Inf(1), 1.5, "", "  ", "abc", "10tb", "2gb", "999999999999999999999",
		struct{}{},
	}
	for _, in := range invalid {
		if _, err := ParseBatchByteSizeLimit(in); err == nil {
			t.Fatalf("expected error for %v (%T)", in, in)
		}
	}
}

func TestValidateAndIdentifiers(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("expected valid config, got %v", err)
	}
	if err := (*Connector)(nil).Validate(); err == nil {
		t.Fatal("expected error for nil Connector")
	}

	// Valid DSN skips host/port check.
	dsnCfg := validConfig()
	dsnCfg.SQL.Host = ""
	dsnCfg.SQL.Port = 0
	dsnCfg.SQL.DBName = ""
	dsnCfg.SQL.DSN = "postgres://u:p@localhost:5432/db?sslmode=disable"
	if err := dsnCfg.Validate(); err != nil {
		t.Fatalf("expected valid DSN config, got %v", err)
	}

	// Valid sqlite skips host/port check.
	liteCfg := &Connector{SQL: SQL{DriverName: "sqlite3", DBName: ":memory:"}}
	liteCfg.ApplyDefaults()
	if err := liteCfg.Validate(); err != nil {
		t.Fatalf("expected valid sqlite config, got %v", err)
	}

	neg := -time.Second
	cases := []struct {
		name    string
		mutate  func(*Connector)
		wantSub string
	}{
		{"bad dialect", func(c *Connector) { c.SQL.Dialect = "oracle" }, "sql.dialect"},
		{"empty driver", func(c *Connector) { c.SQL.DriverName = " " }, "sql.driverName"},
		{"driver control char", func(c *Connector) { c.SQL.DriverName = "pg\n" }, "sql.driverName"},
		{"dsn nul", func(c *Connector) { c.SQL.DSN = "a\x00b" }, "sql.dsn"},
		{"sqlite empty db", func(c *Connector) { c.SQL.DriverName = "sqlite"; c.SQL.DBName = "" }, "sql.dbName"},
		{"empty host", func(c *Connector) { c.SQL.Host = "" }, "sql.host"},
		{"host with scheme", func(c *Connector) { c.SQL.Host = "postgres://db" }, "sql.host"},
		{"host with credentials", func(c *Connector) { c.SQL.Host = "u:p@db" }, "sql.host"},
		{"host with space", func(c *Connector) { c.SQL.Host = "db 1" }, "sql.host"},
		{"zero port", func(c *Connector) { c.SQL.Port = 0 }, "sql.port"},
		{"empty db", func(c *Connector) { c.SQL.DBName = "" }, "sql.dbName"},
		{"password control char", func(c *Connector) { c.SQL.Password = "a\rb" }, "sql.password"},
		{"invalid pg sslMode", func(c *Connector) { c.SQL.SslMode = "bogus" }, "sql.sslMode"},
		{"batchSizeLimit too small", func(c *Connector) { c.SQL.BatchSizeLimit = 0 }, "batchSizeLimit"},
		{"batchSizeLimit too large", func(c *Connector) { c.SQL.BatchSizeLimit = 200000 }, "batchSizeLimit"},
		{"bad byte size", func(c *Connector) { c.SQL.BatchByteSizeLimit = "0mb" }, "batchByteSizeLimit"},
		{"bad concurrency", func(c *Connector) { c.SQL.ConcurrentRequest = 300 }, "concurrentRequest"},
		{"bad maxParams", func(c *Connector) { c.SQL.MaxParamsPerQuery = -1 }, "maxParamsPerQuery"},
		{"bad batchTicker", func(c *Connector) { c.SQL.BatchTickerDuration = 0 }, "batchTickerDuration"},
		{"neg commitTicker", func(c *Connector) { c.SQL.BatchCommitTickerDuration = &neg }, "batchCommitTickerDuration"},
		{"bad connectTimeout", func(c *Connector) { c.SQL.ConnectTimeout = 0 }, "connectTimeout"},
		{"bad queryTimeout", func(c *Connector) { c.SQL.QueryTimeout = 0 }, "queryTimeout"},
		{"neg maxOpen", func(c *Connector) { c.SQL.MaxOpenConns = -1 }, "maxOpenConns"},
		{"neg maxIdle", func(c *Connector) { c.SQL.MaxIdleConns = -1 }, "maxIdleConns"},
		{"idle > open", func(c *Connector) { c.SQL.MaxOpenConns = 4; c.SQL.MaxIdleConns = 8 }, "maxIdleConns"},
		{"neg lifetime", func(c *Connector) { c.SQL.ConnMaxLifetime = -1 }, "connMaxLifetime"},
		{"neg idleTime", func(c *Connector) { c.SQL.ConnMaxIdleTime = -1 }, "connMaxIdleTime"},
		{"retry bad max", func(c *Connector) {
			c.SQL.Retry = Retry{Enabled: true, MaxRetries: 0, InitialInterval: time.Second, MaxInterval: time.Second}
		}, "maxRetries"},
		{"retry bad initial", func(c *Connector) {
			c.SQL.Retry = Retry{Enabled: true, MaxRetries: 1, InitialInterval: 0, MaxInterval: time.Second}
		}, "initialInterval"},
		{"retry max < initial", func(c *Connector) {
			c.SQL.Retry = Retry{Enabled: true, MaxRetries: 1, InitialInterval: time.Second, MaxInterval: time.Millisecond}
		}, "maxInterval"},
		{"padded collection", func(c *Connector) { c.SQL.CollectionTableMapping[0].Collection = " _default " }, "collection"},
		{"dup collection", func(c *Connector) {
			c.SQL.CollectionTableMapping = append(c.SQL.CollectionTableMapping, c.SQL.CollectionTableMapping[0])
		}, "duplicate"},
		{"sqli table", func(c *Connector) { c.SQL.CollectionTableMapping[0].TableName = "t; DROP TABLE users" }, "tableName"},
		{"too many table segments", func(c *Connector) { c.SQL.CollectionTableMapping[0].TableName = "a.b.c.d" }, "tableName"},
		{"digit start ident", func(c *Connector) { c.SQL.CollectionTableMapping[0].KeyColumnName = "1id" }, "keyColumnName"},
		{"dot in column", func(c *Connector) { c.SQL.CollectionTableMapping[0].ValueColumnName = "a.b" }, "valueColumnName"},
		{"bad audit created", func(c *Connector) {
			c.SQL.CollectionTableMapping[0].Audit.Enabled = true
			c.SQL.CollectionTableMapping[0].Audit.CreatedAtColumnName = "bad-col"
		}, "createdAtColumnName"},
		{"bad audit updated", func(c *Connector) {
			c.SQL.CollectionTableMapping[0].Audit.Enabled = true
			c.SQL.CollectionTableMapping[0].Audit.UpdatedAtColumnName = "bad col"
		}, "updatedAtColumnName"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mutate(c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got %v", tc.wantSub, err)
			}
		})
	}
}

func TestCredentialRedaction(t *testing.T) {
	cfg := validConfig()
	cfg.SQL.Password = "SQL_SUPER_SECRET"
	cfg.SQL.DSN = "postgres://alice:DSN_SEC]RET@db.internal:5432/orders?password=QUERY_SECRET"
	cfg.Dcp.Password = "CB_SUPER_SECRET"
	cfg.Dcp.API.AuthToken = "API_TOKEN_SECRET"
	cfg.Dcp.Metadata.Config = map[string]string{
		"password": "META_SECRET",
		"hosts":    "http://u:HOST_SECRET@127.0.0.1:8091",
		"bucket":   "checkpoints",
	}

	raw, err := json.Marshal(*cfg)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("cfg", "connector", *cfg, "sql", cfg.SQL)
	combined := string(raw) + "\n" + cfg.String() + "\n" + cfg.SQL.String() + "\n" + buf.String()

	for _, secret := range []string{
		"SQL_SUPER_SECRET", "DSN_SEC]RET", "QUERY_SECRET", "CB_SUPER_SECRET",
		"API_TOKEN_SECRET", "META_SECRET", "HOST_SECRET",
	} {
		if strings.Contains(combined, secret) {
			t.Fatalf("secret %q leaked in output: %s", secret, combined)
		}
	}

	tests := []struct {
		in         string
		mustNot    string
		mustRemain string
	}{
		{"host=db user=app password='my \\'sec ret\\'' dbname=x", "sec ret", "dbname=x"},
		{"Server=h;User Id=sa;Pwd=OdbcSecret!;Database=d", "OdbcSecret", "Database=d"},
		{"dial app:MySqlPass@tcp(db:3306)/shop failed", "MySqlPass", "tcp(db:3306)/shop"},
		{`{"err":"https://u:p}w@host:443/x"}`, "p}w", "host:443/x"},
		{"contact ops@example.com", "", "ops@example.com"},
		{"weird ://not-a-url", "", "://not-a-url"},
	}
	for _, tc := range tests {
		got := SanitizeCredentialsInText(tc.in)
		if tc.mustNot != "" && strings.Contains(got, tc.mustNot) {
			t.Fatalf("secret %q leaked in %q", tc.mustNot, got)
		}
		if tc.mustRemain != "" && !strings.Contains(got, tc.mustRemain) {
			t.Fatalf("expected %q in %q", tc.mustRemain, got)
		}
	}
}

func FuzzParseBatchByteSizeLimit(f *testing.F) {
	for _, s := range []string{"", "0", "1mb", "10gb", "99999999999999999999", "abc"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { _, _ = ParseBatchByteSizeLimit(s) })
}

func FuzzSanitizeCredentialsInText(f *testing.F) {
	for _, s := range []string{
		"postgres://u:p]w@h:5432/db?token=abc",
		"host=h password='a b'",
		"u:p@tcp(127.0.0.1:3306)/db",
		"://",
	} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { _ = SanitizeCredentialsInText(s) })
}
