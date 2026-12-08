package sql

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Model represents an executable SQL action emitted by a Mapper or BatchMapper.
type Model interface {
	Convert() *ExecArgs
}

// DialectModel converts a typed model using the connector's active SQL dialect.
type DialectModel interface {
	Model
	ConvertWithDialect(d Dialect) (*ExecArgs, error)
}

// KeyedModel optionally exposes an explicit ordering key used by the concurrent
// bulk pipeline to serialize conflicting writes across in-flight batches.
type KeyedModel interface {
	OrderingKey() string
}

// ExecArgs holds a parameterized SQL query and its positional arguments.
type ExecArgs struct {
	Query string
	Args  []any
}

// Raw executes an arbitrary parameterized SQL query.
// Set Key when multiple distinct Couchbase documents update the same SQL row
// under concurrentRequest > 1.
type Raw struct {
	Query string
	Key   string
	Table string
	Args  []any
}

// Convert returns the raw query and positional arguments.
func (u *Raw) Convert() *ExecArgs {
	if u == nil {
		return &ExecArgs{}
	}
	return &ExecArgs{
		Query: u.Query,
		Args:  u.Args,
	}
}

// OrderingKey returns the caller-supplied ordering key for pipelined execution.
func (u *Raw) OrderingKey() string {
	if u == nil {
		return ""
	}
	return u.Key
}

// Insert represents a structured INSERT action that can be automatically coalesced
// with contiguous Insert actions targeting the same table and column list.
type Insert struct {
	Table           string
	CreatedAtColumn string
	UpdatedAtColumn string
	Key             string
	Columns         []string
	Values          []any
}

// NewInsert creates a typed Insert action.
func NewInsert(table string, columns []string, values []any) *Insert {
	return &Insert{
		Table:   table,
		Columns: columns,
		Values:  values,
	}
}

// OrderingKey returns the per-(table, key) barrier key when Key is populated.
func (m *Insert) OrderingKey() string {
	if m == nil || m.Key == "" {
		return ""
	}
	return m.Table + "\x00" + m.Key
}

// Convert renders a single-row PostgreSQL INSERT statement (panicking on invalid identifiers/arity).
func (m *Insert) Convert() *ExecArgs {
	args, err := m.ConvertWithDialect(DialectPostgres)
	if err != nil {
		panic(err)
	}
	return args
}

// ConvertWithDialect renders a single-row INSERT statement for dialect d.
func (m *Insert) ConvertWithDialect(d Dialect) (*ExecArgs, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return BuildBatchInsert(d, []*Insert{m})
}

// Validate checks table/column identifiers and value arity.
func (m *Insert) Validate() error {
	if m == nil {
		return errors.New("sql insert: model is nil")
	}
	if err := validateIdents(true, m.Table); err != nil {
		return err
	}
	if len(m.Columns) == 0 {
		return errors.New("sql insert: columns cannot be empty")
	}
	if len(m.Columns) != len(m.Values) {
		return fmt.Errorf("sql insert: columns (%d) and values (%d) length mismatch", len(m.Columns), len(m.Values))
	}
	if err := validateIdents(false, m.Columns...); err != nil {
		return err
	}
	if m.CreatedAtColumn != "" {
		if err := validateIdents(false, m.CreatedAtColumn); err != nil {
			return err
		}
	}
	if m.UpdatedAtColumn != "" {
		if err := validateIdents(false, m.UpdatedAtColumn); err != nil {
			return err
		}
	}
	return nil
}

// Upsert represents a structured INSERT ... ON CONFLICT / ON DUPLICATE KEY / MERGE
// action that is automatically coalesced into multi-row statements per batch with
// duplicate conflict-key deduplication (preventing PostgreSQL SQLSTATE 21000).
type Upsert struct {
	Table           string
	CreatedAtColumn string
	UpdatedAtColumn string
	Key             string
	Columns         []string
	ConflictColumns []string
	UpdateColumns   []string
	Values          []any
}

// NewUpsert creates a typed Upsert action. When updateColumns is empty, every
// column in columns outside conflictColumns is updated on conflict.
func NewUpsert(table string, columns []string, values []any, conflictColumns []string, updateColumns ...string) *Upsert {
	return &Upsert{
		Table:           table,
		Columns:         columns,
		Values:          values,
		ConflictColumns: conflictColumns,
		UpdateColumns:   updateColumns,
	}
}

// OrderingKey returns the per-(table, key) barrier key when Key is populated.
func (m *Upsert) OrderingKey() string {
	if m == nil || m.Key == "" {
		return ""
	}
	return m.Table + "\x00" + m.Key
}

// EffectiveUpdateColumns returns UpdateColumns if explicitly supplied, otherwise
// all Columns not present in ConflictColumns.
func (m *Upsert) EffectiveUpdateColumns() []string {
	if len(m.UpdateColumns) > 0 {
		return m.UpdateColumns
	}
	out := make([]string, 0, len(m.Columns))
	for _, col := range m.Columns {
		if !slices.Contains(m.ConflictColumns, col) {
			out = append(out, col)
		}
	}
	return out
}

// ConflictKey builds a canonical key representing this row's conflict column values
// so duplicate rows in the same multi-row upsert batch can be safely deduplicated.
func (m *Upsert) ConflictKey() (string, bool) {
	if len(m.ConflictColumns) == 0 {
		return "", false
	}
	if len(m.ConflictColumns) == 1 {
		idx := slices.Index(m.Columns, m.ConflictColumns[0])
		if idx < 0 || idx >= len(m.Values) {
			return "", false
		}
		if s, ok := m.Values[idx].(string); ok {
			return "s:" + s, true
		}
	}
	var b strings.Builder
	for _, cc := range m.ConflictColumns {
		idx := slices.Index(m.Columns, cc)
		if idx < 0 || idx >= len(m.Values) {
			return "", false
		}
		fmt.Fprintf(&b, "%T:%v\x00", m.Values[idx], m.Values[idx])
	}
	return b.String(), true
}

// Convert renders a single-row PostgreSQL UPSERT statement.
func (m *Upsert) Convert() *ExecArgs {
	args, err := m.ConvertWithDialect(DialectPostgres)
	if err != nil {
		panic(err)
	}
	return args
}

// ConvertWithDialect renders a single-row UPSERT statement for dialect d.
func (m *Upsert) ConvertWithDialect(d Dialect) (*ExecArgs, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return BuildBatchUpsert(d, []*Upsert{m})
}

// Validate checks identifiers, conflict columns, and value arity.
func (m *Upsert) Validate() error {
	if m == nil {
		return errors.New("sql upsert: model is nil")
	}
	if err := validateIdents(true, m.Table); err != nil {
		return err
	}
	if len(m.Columns) == 0 {
		return errors.New("sql upsert: columns cannot be empty")
	}
	if len(m.Columns) != len(m.Values) {
		return fmt.Errorf("sql upsert: columns (%d) and values (%d) length mismatch", len(m.Columns), len(m.Values))
	}
	if len(m.ConflictColumns) == 0 {
		return errors.New("sql upsert: conflictColumns cannot be empty")
	}
	if err := validateIdents(false, m.Columns...); err != nil {
		return err
	}
	if err := validateIdents(false, m.ConflictColumns...); err != nil {
		return err
	}
	if err := validateIdents(false, m.UpdateColumns...); err != nil {
		return err
	}
	if m.CreatedAtColumn != "" {
		if err := validateIdents(false, m.CreatedAtColumn); err != nil {
			return err
		}
	}
	if m.UpdatedAtColumn != "" {
		if err := validateIdents(false, m.UpdatedAtColumn); err != nil {
			return err
		}
	}
	return nil
}

// Update represents a structured parameterized UPDATE statement.
type Update struct {
	Table           string
	UpdatedAtColumn string
	Key             string
	Columns         []string
	WhereColumns    []string
	Values          []any
	WhereValues     []any
}

// NewUpdate creates a typed Update action.
func NewUpdate(table string, columns []string, values []any, whereColumns []string, whereValues []any) *Update {
	return &Update{
		Table:        table,
		Columns:      columns,
		Values:       values,
		WhereColumns: whereColumns,
		WhereValues:  whereValues,
	}
}

// OrderingKey returns the per-(table, key) barrier key when Key is populated.
func (m *Update) OrderingKey() string {
	if m == nil || m.Key == "" {
		return ""
	}
	return m.Table + "\x00" + m.Key
}

// Convert renders a PostgreSQL UPDATE statement.
func (m *Update) Convert() *ExecArgs {
	args, err := m.ConvertWithDialect(DialectPostgres)
	if err != nil {
		panic(err)
	}
	return args
}

// ConvertWithDialect renders a dialect-specific UPDATE statement.
func (m *Update) ConvertWithDialect(d Dialect) (*ExecArgs, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("UPDATE ")
	b.WriteString(d.QuoteIdent(m.Table))
	b.WriteString(" SET ")
	args := make([]any, 0, len(m.Values)+len(m.WhereValues))
	paramIdx := 1
	for i, col := range m.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(col))
		b.WriteString(" = ")
		d.WritePlaceholder(&b, paramIdx)
		paramIdx++
		args = append(args, m.Values[i])
	}
	if m.UpdatedAtColumn != "" {
		if len(m.Columns) > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(m.UpdatedAtColumn))
		b.WriteString(" = ")
		b.WriteString(d.CurrentTimestamp())
	}
	b.WriteString(" WHERE ")
	for i, col := range m.WhereColumns {
		if i > 0 {
			b.WriteString(" AND ")
		}
		b.WriteString(d.QuoteIdent(col))
		b.WriteString(" = ")
		d.WritePlaceholder(&b, paramIdx)
		paramIdx++
		args = append(args, m.WhereValues[i])
	}
	return &ExecArgs{Query: b.String(), Args: args}, nil
}

// Validate checks identifiers, SET columns, and WHERE predicates (refusing full-table updates).
func (m *Update) Validate() error {
	if m == nil {
		return errors.New("sql update: model is nil")
	}
	if err := validateIdents(true, m.Table); err != nil {
		return err
	}
	if len(m.Columns) == 0 && m.UpdatedAtColumn == "" {
		return errors.New("sql update: columns cannot be empty")
	}
	if len(m.Columns) != len(m.Values) {
		return fmt.Errorf("sql update: columns (%d) and values (%d) length mismatch", len(m.Columns), len(m.Values))
	}
	if len(m.WhereColumns) == 0 {
		return errors.New("sql update: whereColumns cannot be empty")
	}
	if len(m.WhereColumns) != len(m.WhereValues) {
		return fmt.Errorf("sql update: whereColumns (%d) and whereValues (%d) length mismatch", len(m.WhereColumns), len(m.WhereValues))
	}
	if err := validateIdents(false, m.Columns...); err != nil {
		return err
	}
	if err := validateIdents(false, m.WhereColumns...); err != nil {
		return err
	}
	if m.UpdatedAtColumn != "" {
		return validateIdents(false, m.UpdatedAtColumn)
	}
	return nil
}

// Delete represents a structured DELETE action that is automatically coalesced
// into multi-row DELETE ... WHERE key IN (...) statements per batch.
type Delete struct {
	Table      string
	Key        string
	KeyColumns []string
	KeyValues  []any
}

// NewDelete creates a typed Delete action.
func NewDelete(table string, keyColumns []string, keyValues []any) *Delete {
	return &Delete{
		Table:      table,
		KeyColumns: keyColumns,
		KeyValues:  keyValues,
	}
}

// OrderingKey returns the per-(table, key) barrier key when Key is populated.
func (m *Delete) OrderingKey() string {
	if m == nil || m.Key == "" {
		return ""
	}
	return m.Table + "\x00" + m.Key
}

// DedupKey returns a canonical representation of KeyValues for batch deduplication.
func (m *Delete) DedupKey() string {
	if len(m.KeyValues) == 1 {
		if s, ok := m.KeyValues[0].(string); ok {
			return "s:" + s
		}
	}
	var b strings.Builder
	for _, v := range m.KeyValues {
		fmt.Fprintf(&b, "%T:%v\x00", v, v)
	}
	return b.String()
}

// Convert renders a single-row PostgreSQL DELETE statement.
func (m *Delete) Convert() *ExecArgs {
	args, err := m.ConvertWithDialect(DialectPostgres)
	if err != nil {
		panic(err)
	}
	return args
}

// ConvertWithDialect renders a single-row DELETE statement for dialect d.
func (m *Delete) ConvertWithDialect(d Dialect) (*ExecArgs, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return BuildBatchDelete(d, []*Delete{m})
}

// Validate checks table/key column identifiers and refuses full-table deletes.
func (m *Delete) Validate() error {
	if m == nil {
		return errors.New("sql delete: model is nil")
	}
	if err := validateIdents(true, m.Table); err != nil {
		return err
	}
	if len(m.KeyColumns) == 0 {
		return errors.New("sql delete: keyColumns cannot be empty")
	}
	if len(m.KeyColumns) != len(m.KeyValues) {
		return fmt.Errorf("sql delete: keyColumns (%d) and keyValues (%d) length mismatch", len(m.KeyColumns), len(m.KeyValues))
	}
	return validateIdents(false, m.KeyColumns...)
}

// BuildBatchInsert builds a single multi-row parameterized INSERT statement for
// homogeneous validated Insert models sharing table, columns, and audit columns.
func BuildBatchInsert(d Dialect, rows []*Insert) (*ExecArgs, error) {
	if len(rows) == 0 {
		return nil, errors.New("sql batch insert: empty rows")
	}
	first := rows[0]
	var b strings.Builder
	b.Grow(128 + len(rows)*(len(first.Columns)*8+48))
	writeInsertHeader(&b, d, first.Table, first.Columns, first.CreatedAtColumn, first.UpdatedAtColumn)
	args := make([]any, 0, len(rows)*len(first.Columns))
	ts := d.CurrentTimestamp()
	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			b.WriteString(", ")
		}
		paramIdx = writeValueTuple(&b, d, row.Values, first.CreatedAtColumn, first.UpdatedAtColumn, ts, paramIdx)
		args = append(args, row.Values...)
	}
	return &ExecArgs{Query: b.String(), Args: args}, nil
}

// BuildBatchUpsert builds a single multi-row parameterized UPSERT statement for
// homogeneous validated Upsert models sharing table, columns, conflict, update, and audit columns.
func BuildBatchUpsert(d Dialect, rows []*Upsert) (*ExecArgs, error) {
	if len(rows) == 0 {
		return nil, errors.New("sql batch upsert: empty rows")
	}
	if d == DialectSQLServer {
		return buildSQLServerBatchMerge(d, rows), nil
	}
	first := rows[0]
	var b strings.Builder
	b.Grow(128 + len(rows)*(len(first.Columns)*8+48))
	writeInsertHeader(&b, d, first.Table, first.Columns, first.CreatedAtColumn, first.UpdatedAtColumn)
	args := make([]any, 0, len(rows)*len(first.Columns))
	ts := d.CurrentTimestamp()
	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			b.WriteString(", ")
		}
		paramIdx = writeValueTuple(&b, d, row.Values, first.CreatedAtColumn, first.UpdatedAtColumn, ts, paramIdx)
		args = append(args, row.Values...)
	}

	updateCols := first.EffectiveUpdateColumns()
	if d == DialectMySQL {
		writeMySQLDuplicateUpdate(&b, d, first, updateCols, ts)
		return &ExecArgs{Query: b.String(), Args: args}, nil
	}

	b.WriteString(" ON CONFLICT (")
	writeQuotedList(&b, d, first.ConflictColumns)
	b.WriteByte(')')
	if len(updateCols) == 0 && first.UpdatedAtColumn == "" {
		b.WriteString(" DO NOTHING")
		return &ExecArgs{Query: b.String(), Args: args}, nil
	}
	b.WriteString(" DO UPDATE SET ")
	for i, col := range updateCols {
		if i > 0 {
			b.WriteString(", ")
		}
		qc := d.QuoteIdent(col)
		b.WriteString(qc)
		b.WriteString(" = EXCLUDED.")
		b.WriteString(qc)
	}
	if first.UpdatedAtColumn != "" {
		if len(updateCols) > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(first.UpdatedAtColumn))
		b.WriteString(" = ")
		b.WriteString(ts)
	}
	return &ExecArgs{Query: b.String(), Args: args}, nil
}

func writeMySQLDuplicateUpdate(b *strings.Builder, d Dialect, first *Upsert, updateCols []string, ts string) {
	b.WriteString(" ON DUPLICATE KEY UPDATE ")
	if len(updateCols) == 0 && first.UpdatedAtColumn == "" {
		// No-op self-assignment so MySQL skips duplicate key errors without mutating rows.
		qc := d.QuoteIdent(first.ConflictColumns[0])
		b.WriteString(qc)
		b.WriteString(" = ")
		b.WriteString(qc)
		return
	}
	for i, col := range updateCols {
		if i > 0 {
			b.WriteString(", ")
		}
		qc := d.QuoteIdent(col)
		b.WriteString(qc)
		b.WriteString(" = VALUES(")
		b.WriteString(qc)
		b.WriteByte(')')
	}
	if first.UpdatedAtColumn != "" {
		if len(updateCols) > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(first.UpdatedAtColumn))
		b.WriteString(" = ")
		b.WriteString(ts)
	}
}

func buildSQLServerBatchMerge(d Dialect, rows []*Upsert) *ExecArgs {
	first := rows[0]
	ts := d.CurrentTimestamp()
	args := make([]any, 0, len(rows)*len(first.Columns))
	var b strings.Builder
	b.Grow(256 + len(rows)*(len(first.Columns)*8+8))
	b.WriteString("MERGE INTO ")
	b.WriteString(d.QuoteIdent(first.Table))
	b.WriteString(" AS t USING (VALUES ")
	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for cIdx := range row.Values {
			if cIdx > 0 {
				b.WriteString(", ")
			}
			d.WritePlaceholder(&b, paramIdx)
			paramIdx++
		}
		b.WriteByte(')')
		args = append(args, row.Values...)
	}
	b.WriteString(") AS s (")
	writeQuotedList(&b, d, first.Columns)
	b.WriteString(") ON ")
	for i, cc := range first.ConflictColumns {
		if i > 0 {
			b.WriteString(" AND ")
		}
		qc := d.QuoteIdent(cc)
		b.WriteString("t.")
		b.WriteString(qc)
		b.WriteString(" = s.")
		b.WriteString(qc)
	}
	updateCols := first.EffectiveUpdateColumns()
	if len(updateCols) > 0 || first.UpdatedAtColumn != "" {
		b.WriteString(" WHEN MATCHED THEN UPDATE SET ")
		for i, col := range updateCols {
			if i > 0 {
				b.WriteString(", ")
			}
			qc := d.QuoteIdent(col)
			b.WriteString("t.")
			b.WriteString(qc)
			b.WriteString(" = s.")
			b.WriteString(qc)
		}
		if first.UpdatedAtColumn != "" {
			if len(updateCols) > 0 {
				b.WriteString(", ")
			}
			b.WriteString("t.")
			b.WriteString(d.QuoteIdent(first.UpdatedAtColumn))
			b.WriteString(" = ")
			b.WriteString(ts)
		}
	}
	writeSQLServerMergeNotMatched(&b, d, first, ts)
	return &ExecArgs{Query: b.String(), Args: args}
}

func writeSQLServerMergeNotMatched(b *strings.Builder, d Dialect, first *Upsert, ts string) {
	b.WriteString(" WHEN NOT MATCHED THEN INSERT (")
	writeQuotedList(b, d, first.Columns)
	if first.CreatedAtColumn != "" {
		b.WriteString(", ")
		b.WriteString(d.QuoteIdent(first.CreatedAtColumn))
	}
	if first.UpdatedAtColumn != "" {
		b.WriteString(", ")
		b.WriteString(d.QuoteIdent(first.UpdatedAtColumn))
	}
	b.WriteString(") VALUES (")
	for i, col := range first.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("s.")
		b.WriteString(d.QuoteIdent(col))
	}
	if first.CreatedAtColumn != "" {
		b.WriteString(", ")
		b.WriteString(ts)
	}
	if first.UpdatedAtColumn != "" {
		b.WriteString(", ")
		b.WriteString(ts)
	}
	b.WriteString(");")
}

// BuildBatchDelete builds a single multi-row parameterized DELETE statement for
// homogeneous validated Delete models sharing table and key columns.
func BuildBatchDelete(d Dialect, rows []*Delete) (*ExecArgs, error) {
	if len(rows) == 0 {
		return nil, errors.New("sql batch delete: empty rows")
	}
	first := rows[0]
	var b strings.Builder
	b.Grow(64 + len(rows)*(len(first.KeyColumns)*8+4))
	b.WriteString("DELETE FROM ")
	b.WriteString(d.QuoteIdent(first.Table))
	b.WriteString(" WHERE ")

	keyCount := len(first.KeyColumns)
	args := make([]any, 0, len(rows)*keyCount)
	if keyCount == 1 {
		b.WriteString(d.QuoteIdent(first.KeyColumns[0]))
		if len(rows) == 1 {
			b.WriteString(" = ")
			d.WritePlaceholder(&b, 1)
			args = append(args, rows[0].KeyValues[0])
			return &ExecArgs{Query: b.String(), Args: args}, nil
		}
		b.WriteString(" IN (")
		for i, row := range rows {
			if i > 0 {
				b.WriteString(", ")
			}
			d.WritePlaceholder(&b, i+1)
			args = append(args, row.KeyValues[0])
		}
		b.WriteByte(')')
		return &ExecArgs{Query: b.String(), Args: args}, nil
	}

	if d == DialectSQLServer {
		paramIdx := 1
		for rIdx, row := range rows {
			if rIdx > 0 {
				b.WriteString(" OR ")
			}
			b.WriteByte('(')
			for cIdx, col := range first.KeyColumns {
				if cIdx > 0 {
					b.WriteString(" AND ")
				}
				b.WriteString(d.QuoteIdent(col))
				b.WriteString(" = ")
				d.WritePlaceholder(&b, paramIdx)
				paramIdx++
			}
			b.WriteByte(')')
			args = append(args, row.KeyValues...)
		}
		return &ExecArgs{Query: b.String(), Args: args}, nil
	}

	b.WriteByte('(')
	writeQuotedList(&b, d, first.KeyColumns)
	b.WriteString(") IN (")
	paramIdx := 1
	for rIdx, row := range rows {
		if rIdx > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for cIdx := range row.KeyValues {
			if cIdx > 0 {
				b.WriteString(", ")
			}
			d.WritePlaceholder(&b, paramIdx)
			paramIdx++
		}
		b.WriteByte(')')
		args = append(args, row.KeyValues...)
	}
	b.WriteByte(')')
	return &ExecArgs{Query: b.String(), Args: args}, nil
}

func writeInsertHeader(b *strings.Builder, d Dialect, table string, cols []string, createdCol, updatedCol string) {
	b.WriteString("INSERT INTO ")
	b.WriteString(d.QuoteIdent(table))
	b.WriteString(" (")
	writeQuotedList(b, d, cols)
	if createdCol != "" {
		b.WriteString(", ")
		b.WriteString(d.QuoteIdent(createdCol))
	}
	if updatedCol != "" {
		b.WriteString(", ")
		b.WriteString(d.QuoteIdent(updatedCol))
	}
	b.WriteString(") VALUES ")
}

func writeValueTuple(
	b *strings.Builder,
	d Dialect,
	vals []any,
	createdCol string,
	updatedCol string,
	ts string,
	startIdx int,
) int {
	b.WriteByte('(')
	paramIdx := startIdx
	for i := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		d.WritePlaceholder(b, paramIdx)
		paramIdx++
	}
	if createdCol != "" {
		b.WriteString(", ")
		b.WriteString(ts)
	}
	if updatedCol != "" {
		b.WriteString(", ")
		b.WriteString(ts)
	}
	b.WriteByte(')')
	return paramIdx
}

func writeQuotedList(b *strings.Builder, d Dialect, cols []string) {
	for i, col := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(d.QuoteIdent(col))
	}
}
