package sql

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Trendyol/go-dcp-sql/config"
)

// Dialect encapsulates SQL identifier quoting, placeholder numbering,
// parameter ceilings, and upsert syntax across supported engines.
type Dialect string

const (
	DialectPostgres  Dialect = config.DialectPostgres
	DialectMySQL     Dialect = config.DialectMySQL
	DialectSQLite    Dialect = config.DialectSQLite
	DialectSQLServer Dialect = config.DialectSQLServer
)

// ParseDialect normalizes a dialect string (falling back to Postgres when empty).
func ParseDialect(name string) (Dialect, error) {
	resolved, err := config.ResolveDialect(name, "")
	if err != nil {
		return "", err
	}
	return Dialect(resolved), nil
}

// QuoteIdent quotes a validated SQL identifier (supporting dot-qualified table names).
func (d Dialect) QuoteIdent(ident string) string {
	parts := strings.Split(ident, ".")
	for i, part := range parts {
		switch d {
		case DialectMySQL:
			parts[i] = "`" + part + "`"
		case DialectSQLServer:
			parts[i] = "[" + part + "]"
		default:
			parts[i] = `"` + part + `"`
		}
	}
	return strings.Join(parts, ".")
}

// Placeholder formats the 1-based positional parameter placeholder for d.
func (d Dialect) Placeholder(index int) string {
	switch d {
	case DialectMySQL, DialectSQLite:
		return "?"
	case DialectSQLServer:
		return "@p" + strconv.Itoa(index)
	default:
		return "$" + strconv.Itoa(index)
	}
}

// WritePlaceholder appends the 1-based positional placeholder into b without extra allocations.
func (d Dialect) WritePlaceholder(b *strings.Builder, index int) {
	switch d {
	case DialectMySQL, DialectSQLite:
		b.WriteByte('?')
	case DialectSQLServer:
		b.WriteString("@p")
		b.WriteString(strconv.Itoa(index))
	default:
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(index))
	}
}

// CurrentTimestamp returns the standard SQL expression for current timestamp in d.
func (d Dialect) CurrentTimestamp() string {
	switch d {
	case DialectSQLServer:
		return "SYSUTCDATETIME()"
	default:
		return "CURRENT_TIMESTAMP"
	}
}

// DefaultMaxParams returns the conservative bind-parameter ceiling for d.
func (d Dialect) DefaultMaxParams() int {
	return config.DefaultMaxParamsForDialect(string(d))
}

func validateIdents(allowQualified bool, idents ...string) error {
	for _, id := range idents {
		if err := config.ValidateSQLIdentifier(id, allowQualified); err != nil {
			return fmt.Errorf("sql model: %w", err)
		}
	}
	return nil
}
