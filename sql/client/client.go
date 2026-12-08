package client

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Trendyol/go-dcp-sql/config"
)

func quoteLibpqValue(v string) string {
	var b strings.Builder
	b.Grow(len(v) + 2)
	b.WriteByte('\'')
	for i := range len(v) {
		ch := v[i]
		if ch == '\\' || ch == '\'' {
			b.WriteByte('\\')
		}
		b.WriteByte(ch)
	}
	b.WriteByte('\'')
	return b.String()
}

// BuildDSN constructs a safely escaped, dialect-specific DSN from cfg
// (or returns cfg.DSN verbatim when explicitly provided).
func BuildDSN(cfg config.SQL) (string, error) {
	if strings.TrimSpace(cfg.DSN) != "" {
		return cfg.DSN, nil
	}
	dialect, err := config.ResolveDialect(cfg.Dialect, cfg.DriverName)
	if err != nil {
		return "", err
	}
	switch dialect {
	case config.DialectSQLite:
		if strings.TrimSpace(cfg.DBName) == "" {
			return "", errors.New("sqlite dbName cannot be empty")
		}
		return cfg.DBName, nil
	case config.DialectMySQL:
		params := url.Values{}
		params.Set("parseTime", "true")
		if cfg.ConnectTimeout > 0 {
			params.Set("timeout", cfg.ConnectTimeout.String())
		}
		if cfg.SslMode != "" && cfg.SslMode != "disable" {
			params.Set("tls", cfg.SslMode)
		}
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
		auth := ""
		if cfg.User != "" || cfg.Password != "" {
			auth = cfg.User + ":" + cfg.Password + "@"
		}
		return fmt.Sprintf("%stcp(%s)/%s?%s", auth, addr, url.PathEscape(cfg.DBName), params.Encode()), nil
	case config.DialectSQLServer:
		q := url.Values{}
		q.Set("database", cfg.DBName)
		if cfg.SslMode != "" {
			q.Set("encrypt", cfg.SslMode)
		}
		if cfg.ConnectTimeout > 0 {
			secs := max(int(cfg.ConnectTimeout.Seconds()), 1)
			q.Set("connection timeout", strconv.Itoa(secs))
		}
		u := &url.URL{
			Scheme:   "sqlserver",
			Host:     net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
			RawQuery: q.Encode(),
		}
		if cfg.User != "" || cfg.Password != "" {
			u.User = url.UserPassword(cfg.User, cfg.Password)
		}
		return u.String(), nil
	default:
		sslMode := cfg.SslMode
		if sslMode == "" {
			sslMode = "disable"
		}
		var b strings.Builder
		fmt.Fprintf(
			&b,
			"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
			quoteLibpqValue(cfg.Host),
			cfg.Port,
			quoteLibpqValue(cfg.User),
			quoteLibpqValue(cfg.Password),
			quoteLibpqValue(cfg.DBName),
			quoteLibpqValue(sslMode),
		)
		if cfg.ConnectTimeout > 0 {
			secs := max(int(cfg.ConnectTimeout.Seconds()), 1)
			fmt.Fprintf(&b, " connect_timeout=%d", secs)
		}
		return b.String(), nil
	}
}

// ConfigurePool applies connection pool limits from cfg onto db.
func ConfigurePool(db *sql.DB, cfg config.SQL) {
	if db == nil {
		return
	}
	if cfg.MaxOpenConns > 0 {
		db.SetMaxOpenConns(cfg.MaxOpenConns)
	}
	if cfg.MaxIdleConns > 0 {
		db.SetMaxIdleConns(cfg.MaxIdleConns)
	}
	if cfg.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	}
	if cfg.ConnMaxIdleTime > 0 {
		db.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)
	}
}

// NewSQLClient opens a database/sql pool with dialect-aware DSN escaping and pool limits.
func NewSQLClient(cfg config.SQL) (*sql.DB, error) {
	if strings.TrimSpace(cfg.DriverName) == "" {
		return nil, errors.New("sql driverName cannot be empty")
	}
	dsn, err := BuildDSN(cfg)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(cfg.DriverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("sql open (%s): %s", cfg.DriverName, config.SanitizeCredentialsInText(err.Error()))
	}
	ConfigurePool(db, cfg)
	return db, nil
}

// Ping verifies database connectivity within timeout, sanitizing any credentials from errors.
func Ping(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	if db == nil {
		return errors.New("sql client cannot be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("sql ping: %s", config.SanitizeCredentialsInText(err.Error()))
	}
	return nil
}
