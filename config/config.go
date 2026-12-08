package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	dcpConfig "github.com/Trendyol/go-dcp/config"
)

const (
	DialectPostgres  = "postgres"
	DialectMySQL     = "mysql"
	DialectSQLite    = "sqlite"
	DialectSQLServer = "sqlserver"

	defaultSSLMode                   = "disable"
	defaultBatchTickerDuration       = time.Second
	defaultBatchCommitTickerDuration = 5 * time.Second
	defaultBatchSizeLimit            = 1000
	defaultBatchByteSizeLimit        = "10mb"
	defaultConcurrentRequest         = 4
	defaultConnectTimeout            = 10 * time.Second
	defaultQueryTimeout              = 30 * time.Second
	defaultConnMaxLifetime           = 30 * time.Minute
	defaultConnMaxIdleTime           = 5 * time.Minute
	defaultRetryMaxRetries           = 3
	defaultRetryInitialInterval      = 100 * time.Millisecond
	defaultRetryMaxInterval          = 5 * time.Second
	defaultDCPPriority               = "high"

	minBatchSizeLimit    = 1
	maxBatchSizeLimit    = 100_000
	maxBatchByteSize     = 1 << 30 // 1 GiB
	minConcurrentRequest = 1
	maxConcurrentRequest = 256
	maxRetryAttempts     = 20
	maxIdentSegmentLen   = 128

	defaultPostgresMaxParams  = 65000
	defaultMySQLMaxParams     = 65000
	defaultSQLiteMaxParams    = 32000
	defaultSQLServerMaxParams = 2000
)

const redactedValue = "*****"

// Retry configures optional exponential backoff retries for transient SQL errors
// (deadlocks, serialization failures, lock-wait timeouts, and bad connections).
type Retry struct {
	InitialInterval time.Duration `yaml:"initialInterval" mapstructure:"initialInterval"`
	MaxInterval     time.Duration `yaml:"maxInterval" mapstructure:"maxInterval"`
	MaxRetries      int           `yaml:"maxRetries" mapstructure:"maxRetries"`
	Enabled         bool          `yaml:"enabled" mapstructure:"enabled"`
}

// SQL holds database connection, pooling, dialect, batching, concurrency, retry,
// and DefaultMapper collection-to-table mapping settings.
type SQL struct {
	Host                      string                   `yaml:"host" mapstructure:"host"`
	User                      string                   `yaml:"user" mapstructure:"user"`
	Password                  string                   `yaml:"password" mapstructure:"password"`
	DBName                    string                   `yaml:"dbName" mapstructure:"dbName"`
	SslMode                   string                   `yaml:"sslMode" mapstructure:"sslMode"`
	DriverName                string                   `yaml:"driverName" mapstructure:"driverName"`
	Dialect                   string                   `yaml:"dialect" mapstructure:"dialect"`
	DSN                       string                   `yaml:"dsn" mapstructure:"dsn"`
	CollectionTableMapping    []CollectionTableMapping `yaml:"collectionTableMapping,omitempty" mapstructure:"collectionTableMapping"`
	BatchByteSizeLimit        any                      `yaml:"batchByteSizeLimit" mapstructure:"batchByteSizeLimit"`
	BatchCommitTickerDuration *time.Duration           `yaml:"batchCommitTickerDuration" mapstructure:"batchCommitTickerDuration"`
	UseTransactions           *bool                    `yaml:"useTransactions" mapstructure:"useTransactions"`
	PingOnStart               *bool                    `yaml:"pingOnStart" mapstructure:"pingOnStart"`
	BatchTickerDuration       time.Duration            `yaml:"batchTickerDuration" mapstructure:"batchTickerDuration"`
	ConnectTimeout            time.Duration            `yaml:"connectTimeout" mapstructure:"connectTimeout"`
	QueryTimeout              time.Duration            `yaml:"queryTimeout" mapstructure:"queryTimeout"`
	ConnMaxLifetime           time.Duration            `yaml:"connMaxLifetime" mapstructure:"connMaxLifetime"`
	ConnMaxIdleTime           time.Duration            `yaml:"connMaxIdleTime" mapstructure:"connMaxIdleTime"`
	Retry                     Retry                    `yaml:"retry" mapstructure:"retry"`
	BatchSizeLimit            int                      `yaml:"batchSizeLimit" mapstructure:"batchSizeLimit"`
	ConcurrentRequest         int                      `yaml:"concurrentRequest" mapstructure:"concurrentRequest"`
	MaxParamsPerQuery         int                      `yaml:"maxParamsPerQuery" mapstructure:"maxParamsPerQuery"`
	MaxOpenConns              int                      `yaml:"maxOpenConns" mapstructure:"maxOpenConns"`
	MaxIdleConns              int                      `yaml:"maxIdleConns" mapstructure:"maxIdleConns"`
	Port                      uint16                   `yaml:"port" mapstructure:"port"`
	SkipRowsAffected          bool                     `yaml:"skipRowsAffected" mapstructure:"skipRowsAffected"`
}

// CollectionTableMapping maps a Couchbase collection (or "scope.collection") to
// a target SQL table for DefaultMapper.
type CollectionTableMapping struct {
	Collection      string `yaml:"collection" mapstructure:"collection"`
	TableName       string `yaml:"tableName" mapstructure:"tableName"`
	KeyColumnName   string `yaml:"keyColumnName" mapstructure:"keyColumnName"`
	ValueColumnName string `yaml:"valueColumnName" mapstructure:"valueColumnName"`
	Audit           struct {
		CreatedAtColumnName string `yaml:"createdAtColumnName" mapstructure:"createdAtColumnName"`
		UpdatedAtColumnName string `yaml:"updatedAtColumnName" mapstructure:"updatedAtColumnName"`
		Enabled             bool   `yaml:"enabled" mapstructure:"enabled"`
	} `yaml:"audit,omitempty" mapstructure:"audit"`
}

// Connector combines go-dcp settings with SQL sink settings.
type Connector struct {
	SQL SQL           `yaml:"sql" mapstructure:"sql"`
	Dcp dcpConfig.Dcp `yaml:",inline" mapstructure:",squash"`
}

// Clone returns a deep copy of SQL so internal defaulting cannot mutate caller structs.
func (s SQL) Clone() SQL {
	cp := s
	if s.CollectionTableMapping != nil {
		cp.CollectionTableMapping = make([]CollectionTableMapping, len(s.CollectionTableMapping))
		copy(cp.CollectionTableMapping, s.CollectionTableMapping)
	}
	if s.BatchCommitTickerDuration != nil {
		v := *s.BatchCommitTickerDuration
		cp.BatchCommitTickerDuration = &v
	}
	if s.UseTransactions != nil {
		v := *s.UseTransactions
		cp.UseTransactions = &v
	}
	if s.PingOnStart != nil {
		v := *s.PingOnStart
		cp.PingOnStart = &v
	}
	return cp
}

// Clone returns a deep copy of Connector.
func (c *Connector) Clone() *Connector {
	if c == nil {
		return nil
	}
	cp := &Connector{
		SQL: c.SQL.Clone(),
	}
	if dcpClone := c.Dcp.Clone(); dcpClone != nil {
		cp.Dcp = *dcpClone
	}
	return cp
}

// ApplyDefaults populates zero-valued configuration fields with tuned production defaults.
func (c *Connector) ApplyDefaults() {
	if c == nil {
		return
	}
	if c.SQL.SslMode == "" {
		c.SQL.SslMode = defaultSSLMode
	}
	if c.SQL.BatchTickerDuration == 0 {
		c.SQL.BatchTickerDuration = defaultBatchTickerDuration
	}
	if c.SQL.BatchCommitTickerDuration == nil {
		d := defaultBatchCommitTickerDuration
		c.SQL.BatchCommitTickerDuration = &d
	}
	if c.SQL.BatchSizeLimit == 0 {
		c.SQL.BatchSizeLimit = defaultBatchSizeLimit
	}
	if c.SQL.BatchByteSizeLimit == nil || c.SQL.BatchByteSizeLimit == "" {
		c.SQL.BatchByteSizeLimit = defaultBatchByteSizeLimit
	}
	if c.SQL.ConcurrentRequest == 0 {
		c.SQL.ConcurrentRequest = defaultConcurrentRequest
	}
	if c.SQL.ConnectTimeout == 0 {
		c.SQL.ConnectTimeout = defaultConnectTimeout
	}
	if c.SQL.QueryTimeout == 0 {
		c.SQL.QueryTimeout = defaultQueryTimeout
	}
	c.SQL.applyPoolAndRetryDefaults()
	if strings.TrimSpace(c.Dcp.Dcp.Config.Priority) == "" {
		c.Dcp.Dcp.Config.Priority = defaultDCPPriority
	}
}

func (s *SQL) applyPoolAndRetryDefaults() {
	if s.MaxOpenConns == 0 {
		s.MaxOpenConns = max(s.ConcurrentRequest*2, 16)
	}
	if s.MaxIdleConns == 0 {
		s.MaxIdleConns = min(max(s.ConcurrentRequest, 8), s.MaxOpenConns)
	}
	if s.ConnMaxLifetime == 0 {
		s.ConnMaxLifetime = defaultConnMaxLifetime
	}
	if s.ConnMaxIdleTime == 0 {
		s.ConnMaxIdleTime = defaultConnMaxIdleTime
	}
	if s.UseTransactions == nil {
		v := true
		s.UseTransactions = &v
	}
	if s.PingOnStart == nil {
		v := true
		s.PingOnStart = &v
	}
	if s.MaxParamsPerQuery == 0 {
		s.MaxParamsPerQuery = DefaultMaxParamsForDialect(s.EffectiveDialect())
	}
	if s.Retry.Enabled {
		if s.Retry.MaxRetries == 0 {
			s.Retry.MaxRetries = defaultRetryMaxRetries
		}
		if s.Retry.InitialInterval == 0 {
			s.Retry.InitialInterval = defaultRetryInitialInterval
		}
		if s.Retry.MaxInterval == 0 {
			s.Retry.MaxInterval = defaultRetryMaxInterval
		}
	}
}

// EffectiveDialect resolves the configured dialect or infers it from DriverName,
// falling back to postgres for custom wrapped database/sql drivers.
func (s SQL) EffectiveDialect() string {
	d, err := ResolveDialect(s.Dialect, s.DriverName)
	if err != nil {
		return DialectPostgres
	}
	return d
}

// TransactionsEnabled reports whether batch writes are wrapped in SQL transactions.
func (s SQL) TransactionsEnabled() bool {
	return s.UseTransactions == nil || *s.UseTransactions
}

// PingOnStartEnabled reports whether NewBulk pings the database at startup.
func (s SQL) PingOnStartEnabled() bool {
	return s.PingOnStart == nil || *s.PingOnStart
}

// DefaultMaxParamsForDialect returns a conservative per-statement bind-parameter
// ceiling safely below each engine's wire protocol limit.
func DefaultMaxParamsForDialect(dialect string) int {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case DialectMySQL:
		return defaultMySQLMaxParams
	case DialectSQLite:
		return defaultSQLiteMaxParams
	case DialectSQLServer:
		return defaultSQLServerMaxParams
	default:
		return defaultPostgresMaxParams
	}
}

// ResolveDialect validates an explicit dialect override or infers one from driverName.
func ResolveDialect(explicit, driverName string) (string, error) {
	if raw := strings.ToLower(strings.TrimSpace(explicit)); raw != "" {
		switch raw {
		case DialectPostgres, "postgresql", "pg", "pgx":
			return DialectPostgres, nil
		case DialectMySQL, "mariadb":
			return DialectMySQL, nil
		case DialectSQLite, "sqlite3":
			return DialectSQLite, nil
		case DialectSQLServer, "mssql":
			return DialectSQLServer, nil
		default:
			return "", fmt.Errorf(
				"sql.dialect: unsupported value %q (expected postgres, mysql, sqlite, or sqlserver)",
				explicit,
			)
		}
	}
	drv := strings.ToLower(strings.TrimSpace(driverName))
	switch {
	case strings.Contains(drv, "mysql"), strings.Contains(drv, "mariadb"):
		return DialectMySQL, nil
	case strings.Contains(drv, "sqlite"):
		return DialectSQLite, nil
	case strings.Contains(drv, "sqlserver"), strings.Contains(drv, "mssql"), strings.Contains(drv, "azuresql"):
		return DialectSQLServer, nil
	default:
		return DialectPostgres, nil
	}
}

// Validate checks SQL configuration bounds, connectivity fields, and identifier safety.
func (c *Connector) Validate() error {
	if c == nil {
		return errors.New("config cannot be nil")
	}
	return c.SQL.Validate()
}

// Validate checks all SQL sink configuration fields.
func (s SQL) Validate() error {
	dialect, err := ResolveDialect(s.Dialect, s.DriverName)
	if err != nil {
		return err
	}
	if err := s.validateConnection(dialect); err != nil {
		return err
	}
	return s.ValidateRuntime()
}

// ValidateRuntime checks dialect, batching, pooling, retry, and mapping fields
// without requiring host/port/driverName (used when a pre-opened *sql.DB is supplied).
func (s SQL) ValidateRuntime() error {
	if _, err := ResolveDialect(s.Dialect, s.DriverName); err != nil {
		return err
	}
	if err := s.validateBatchAndPool(); err != nil {
		return err
	}
	if err := s.validateRetry(); err != nil {
		return err
	}
	return s.validateMappings()
}

func (s SQL) validateConnection(dialect string) error {
	if strings.TrimSpace(s.DriverName) == "" {
		return errors.New("sql.driverName: cannot be empty")
	}
	if HasControlChar(s.DriverName) || !utf8.ValidString(s.DriverName) {
		return errors.New("sql.driverName: must be valid UTF-8 without control characters")
	}
	if strings.TrimSpace(s.DSN) != "" {
		if !utf8.ValidString(s.DSN) || strings.ContainsRune(s.DSN, '\x00') {
			return errors.New("sql.dsn: must be valid UTF-8 without NUL bytes")
		}
		return nil
	}
	if dialect == DialectSQLite {
		if strings.TrimSpace(s.DBName) == "" {
			return errors.New("sql.dbName: cannot be empty for sqlite when sql.dsn is unset")
		}
		if HasControlChar(s.DBName) || !utf8.ValidString(s.DBName) {
			return errors.New("sql.dbName: must be valid UTF-8 without control characters")
		}
		return nil
	}
	return s.validateHostPortFields(dialect)
}

func (s SQL) validateHostPortFields(dialect string) error {
	if strings.TrimSpace(s.Host) == "" {
		return errors.New("sql.host: cannot be empty when sql.dsn is unset")
	}
	if strings.TrimSpace(s.Host) != s.Host || strings.ContainsAny(s.Host, " \t@") || strings.Contains(s.Host, "://") {
		return errors.New("sql.host: must be a bare hostname or IP without scheme, whitespace, or credentials")
	}
	if HasControlChar(s.Host) || !utf8.ValidString(s.Host) {
		return errors.New("sql.host: must be valid UTF-8 without control characters")
	}
	if s.Port == 0 {
		return errors.New("sql.port: must be between 1 and 65535 when sql.dsn is unset")
	}
	if strings.TrimSpace(s.DBName) == "" {
		return errors.New("sql.dbName: cannot be empty when sql.dsn is unset")
	}
	for _, field := range []struct {
		name string
		val  string
	}{
		{"sql.user", s.User},
		{"sql.password", s.Password},
		{"sql.dbName", s.DBName},
		{"sql.sslMode", s.SslMode},
	} {
		if !utf8.ValidString(field.val) || HasControlChar(field.val) {
			return fmt.Errorf("%s: must be valid UTF-8 without control characters", field.name)
		}
	}
	if dialect == DialectPostgres && s.SslMode != "" {
		switch s.SslMode {
		case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		default:
			return fmt.Errorf("sql.sslMode: invalid PostgreSQL sslmode %q", s.SslMode)
		}
	}
	return nil
}

func (s SQL) validateBatchAndPool() error {
	if s.BatchSizeLimit < minBatchSizeLimit || s.BatchSizeLimit > maxBatchSizeLimit {
		return fmt.Errorf("sql.batchSizeLimit: must be between %d and %d (got %d)", minBatchSizeLimit, maxBatchSizeLimit, s.BatchSizeLimit)
	}
	if _, err := ParseBatchByteSizeLimit(s.BatchByteSizeLimit); err != nil {
		return err
	}
	if s.ConcurrentRequest < minConcurrentRequest || s.ConcurrentRequest > maxConcurrentRequest {
		return fmt.Errorf(
			"sql.concurrentRequest: must be between %d and %d (got %d)",
			minConcurrentRequest, maxConcurrentRequest, s.ConcurrentRequest,
		)
	}
	if s.MaxParamsPerQuery <= 0 {
		return fmt.Errorf("sql.maxParamsPerQuery: must be positive (got %d)", s.MaxParamsPerQuery)
	}
	if s.BatchTickerDuration <= 0 {
		return fmt.Errorf("sql.batchTickerDuration: must be positive (got %v)", s.BatchTickerDuration)
	}
	if s.BatchCommitTickerDuration != nil && *s.BatchCommitTickerDuration < 0 {
		return fmt.Errorf("sql.batchCommitTickerDuration: cannot be negative (got %v)", *s.BatchCommitTickerDuration)
	}
	if s.ConnectTimeout <= 0 {
		return fmt.Errorf("sql.connectTimeout: must be positive (got %v)", s.ConnectTimeout)
	}
	if s.QueryTimeout <= 0 {
		return fmt.Errorf("sql.queryTimeout: must be positive (got %v)", s.QueryTimeout)
	}
	if s.MaxOpenConns < 0 {
		return fmt.Errorf("sql.maxOpenConns: cannot be negative (got %d)", s.MaxOpenConns)
	}
	if s.MaxIdleConns < 0 {
		return fmt.Errorf("sql.maxIdleConns: cannot be negative (got %d)", s.MaxIdleConns)
	}
	if s.MaxOpenConns > 0 && s.MaxIdleConns > s.MaxOpenConns {
		return fmt.Errorf("sql.maxIdleConns (%d) cannot exceed sql.maxOpenConns (%d)", s.MaxIdleConns, s.MaxOpenConns)
	}
	if s.ConnMaxLifetime < 0 {
		return fmt.Errorf("sql.connMaxLifetime: cannot be negative (got %v)", s.ConnMaxLifetime)
	}
	if s.ConnMaxIdleTime < 0 {
		return fmt.Errorf("sql.connMaxIdleTime: cannot be negative (got %v)", s.ConnMaxIdleTime)
	}
	return nil
}

func (s SQL) validateRetry() error {
	if !s.Retry.Enabled {
		return nil
	}
	if s.Retry.MaxRetries < 1 || s.Retry.MaxRetries > maxRetryAttempts {
		return fmt.Errorf("sql.retry.maxRetries: must be between 1 and %d (got %d)", maxRetryAttempts, s.Retry.MaxRetries)
	}
	if s.Retry.InitialInterval <= 0 {
		return fmt.Errorf("sql.retry.initialInterval: must be positive (got %v)", s.Retry.InitialInterval)
	}
	if s.Retry.MaxInterval < s.Retry.InitialInterval {
		return fmt.Errorf(
			"sql.retry.maxInterval (%v) must be >= sql.retry.initialInterval (%v)",
			s.Retry.MaxInterval, s.Retry.InitialInterval,
		)
	}
	return nil
}

func (s SQL) validateMappings() error {
	seen := make(map[string]struct{}, len(s.CollectionTableMapping))
	for i, m := range s.CollectionTableMapping {
		col := strings.TrimSpace(m.Collection)
		if col == "" || col != m.Collection || HasControlChar(col) || !utf8.ValidString(col) {
			return fmt.Errorf("sql.collectionTableMapping[%d].collection: must be valid non-empty UTF-8 without surrounding whitespace", i)
		}
		if _, dup := seen[col]; dup {
			return fmt.Errorf("sql.collectionTableMapping[%d].collection: duplicate mapping for %q", i, col)
		}
		seen[col] = struct{}{}
		if err := ValidateSQLIdentifier(m.TableName, true); err != nil {
			return fmt.Errorf("sql.collectionTableMapping[%d].tableName: %w", i, err)
		}
		if err := ValidateSQLIdentifier(m.KeyColumnName, false); err != nil {
			return fmt.Errorf("sql.collectionTableMapping[%d].keyColumnName: %w", i, err)
		}
		if err := ValidateSQLIdentifier(m.ValueColumnName, false); err != nil {
			return fmt.Errorf("sql.collectionTableMapping[%d].valueColumnName: %w", i, err)
		}
		if m.Audit.Enabled {
			if m.Audit.CreatedAtColumnName != "" {
				if err := ValidateSQLIdentifier(m.Audit.CreatedAtColumnName, false); err != nil {
					return fmt.Errorf("sql.collectionTableMapping[%d].audit.createdAtColumnName: %w", i, err)
				}
			}
			if m.Audit.UpdatedAtColumnName != "" {
				if err := ValidateSQLIdentifier(m.Audit.UpdatedAtColumnName, false); err != nil {
					return fmt.Errorf("sql.collectionTableMapping[%d].audit.updatedAtColumnName: %w", i, err)
				}
			}
		}
	}
	return nil
}

// ValidateSQLIdentifier enforces safe unquoted SQL identifier characters so dynamic
// table/column names cannot introduce SQL injection. When allowQualified is true,
// up to three dot-separated segments (catalog.schema.table) are permitted.
func ValidateSQLIdentifier(ident string, allowQualified bool) error {
	if ident == "" {
		return errors.New("identifier cannot be empty")
	}
	if !utf8.ValidString(ident) || HasControlChar(ident) || strings.TrimSpace(ident) != ident {
		return fmt.Errorf("invalid SQL identifier %q", ident)
	}
	parts := strings.Split(ident, ".")
	if !allowQualified && len(parts) > 1 {
		return fmt.Errorf("column identifier %q must not contain dots", ident)
	}
	if len(parts) > 3 {
		return fmt.Errorf("qualified SQL identifier %q has too many segments", ident)
	}
	for _, seg := range parts {
		if err := validateIdentSegment(ident, seg); err != nil {
			return err
		}
	}
	return nil
}

func validateIdentSegment(ident, seg string) error {
	if len(seg) == 0 || len(seg) > maxIdentSegmentLen {
		return fmt.Errorf("invalid SQL identifier segment %q in %q", seg, ident)
	}
	for idx := range len(seg) {
		ch := seg[idx]
		isLetter := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_'
		isDigit := ch >= '0' && ch <= '9'
		if idx == 0 && !isLetter {
			return fmt.Errorf("SQL identifier %q must start with a letter or underscore", ident)
		}
		if idx > 0 && !isLetter && !isDigit && ch != '$' {
			return fmt.Errorf("SQL identifier %q contains invalid character %q", ident, ch)
		}
	}
	return nil
}

// ParseBatchByteSizeLimit parses integer or human-readable byte limits (e.g. "10mb", "512kb").
func ParseBatchByteSizeLimit(raw any) (int64, error) {
	switch v := raw.(type) {
	case nil:
		return 0, errors.New("sql.batchByteSizeLimit: cannot be nil")
	case int:
		return checkByteLimit(int64(v))
	case int64:
		return checkByteLimit(v)
	case uint64:
		if v > math.MaxInt64 {
			return 0, fmt.Errorf("sql.batchByteSizeLimit: value %d overflows int64", v)
		}
		return checkByteLimit(int64(v))
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return 0, fmt.Errorf("sql.batchByteSizeLimit: must be an integer byte count (got %v)", v)
		}
		return checkByteLimit(int64(v))
	case string:
		return parseHumanByteSize(v)
	default:
		return 0, fmt.Errorf("sql.batchByteSizeLimit: unsupported type %T", raw)
	}
}

func checkByteLimit(n int64) (int64, error) {
	if n <= 0 || n > maxBatchByteSize {
		return 0, fmt.Errorf("sql.batchByteSizeLimit: must be between 1 and %d bytes (got %d)", maxBatchByteSize, n)
	}
	return n, nil
}

func parseHumanByteSize(raw string) (int64, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, errors.New("sql.batchByteSizeLimit: cannot be empty")
	}
	splitIdx := 0
	for splitIdx < len(s) && s[splitIdx] >= '0' && s[splitIdx] <= '9' {
		splitIdx++
	}
	if splitIdx == 0 {
		return 0, fmt.Errorf("sql.batchByteSizeLimit: invalid size %q", raw)
	}
	num, err := strconv.ParseInt(s[:splitIdx], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("sql.batchByteSizeLimit: invalid size %q: %w", raw, err)
	}
	unit := strings.TrimSpace(s[splitIdx:])
	var mult int64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kb", "kib":
		mult = 1 << 10
	case "m", "mb", "mib":
		mult = 1 << 20
	case "g", "gb", "gib":
		mult = 1 << 30
	default:
		return 0, fmt.Errorf("sql.batchByteSizeLimit: unknown unit %q in %q", unit, raw)
	}
	if num > maxBatchByteSize/mult {
		return 0, fmt.Errorf("sql.batchByteSizeLimit: %q exceeds maximum %d bytes", raw, maxBatchByteSize)
	}
	return checkByteLimit(num * mult)
}

// HasControlChar reports whether s contains ASCII control characters (0x00..0x1F or 0x7F).
func HasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

// MarshalJSON redacts Password and DSN credentials before encoding SQL config.
func (s SQL) MarshalJSON() ([]byte, error) {
	type alias SQL
	redacted := alias(s.Clone())
	if redacted.Password != "" {
		redacted.Password = redactedValue
	}
	if redacted.DSN != "" {
		redacted.DSN = RedactDSN(redacted.DSN)
	}
	return json.Marshal(redacted)
}

// String returns a redacted JSON representation of SQL config.
func (s SQL) String() string {
	b, err := json.Marshal(s)
	if err != nil {
		return "SQL{<redacted>}"
	}
	return string(b)
}

// LogValue ensures slog never logs plaintext SQL passwords or DSN secrets.
func (s SQL) LogValue() slog.Value {
	return slog.StringValue(s.String())
}

// MarshalJSON redacts both SQL and DCP secrets before encoding Connector config.
func (c Connector) MarshalJSON() ([]byte, error) {
	cp := c.Clone()
	if cp.Dcp.Password != "" {
		cp.Dcp.Password = redactedValue
	}
	if cp.Dcp.API.AuthToken != "" {
		cp.Dcp.API.AuthToken = redactedValue
	}
	if len(cp.Dcp.Metadata.Config) > 0 {
		sanitized := maps.Clone(cp.Dcp.Metadata.Config)
		for k, v := range sanitized {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "pass") || strings.Contains(lk, "secret") ||
				strings.Contains(lk, "token") || strings.Contains(lk, "key") {
				if v != "" {
					sanitized[k] = redactedValue
				}
				continue
			}
			sanitized[k] = SanitizeCredentialsInText(v)
		}
		cp.Dcp.Metadata.Config = sanitized
	}
	type redactedConnector struct {
		SQL SQL           `json:"SQL"`
		Dcp dcpConfig.Dcp `json:"Dcp"`
	}
	return json.Marshal(redactedConnector{SQL: cp.SQL, Dcp: cp.Dcp})
}

// String returns a redacted JSON representation of Connector config.
func (c Connector) String() string {
	b, err := json.Marshal(c)
	if err != nil {
		return "Connector{<redacted>}"
	}
	return string(b)
}

// LogValue ensures slog never logs plaintext Connector credentials.
func (c Connector) LogValue() slog.Value {
	return slog.StringValue(c.String())
}
