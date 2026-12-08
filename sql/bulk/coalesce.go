package bulk

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	dcpSQL "github.com/Trendyol/go-dcp-sql/sql"
)

const (
	actionKindInsert = "insert"
	actionKindUpsert = "upsert"
	actionKindUpdate = "update"
	actionKindDelete = "delete"
	actionKindRaw    = "raw"
	actionKindCustom = "custom"
	rawTableLabel    = "__raw__"
)

type actionItem struct {
	model       dcpSQL.Model
	orderingKey string
	estBytes    int64
}

type compiledStmt struct {
	execArgs    *dcpSQL.ExecArgs
	kind        string
	table       string
	sourceItems []actionItem
}

func resolveOrderingKey(model dcpSQL.Model, fallbackEventKey string) string {
	if km, ok := model.(dcpSQL.KeyedModel); ok {
		if k := km.OrderingKey(); k != "" {
			return k
		}
	}
	return fallbackEventKey
}

func classifyModel(model dcpSQL.Model) (kind, table string) {
	switch m := model.(type) {
	case *dcpSQL.Insert:
		return actionKindInsert, tableLabelOrDefault(m.Table)
	case *dcpSQL.Upsert:
		return actionKindUpsert, tableLabelOrDefault(m.Table)
	case *dcpSQL.Update:
		return actionKindUpdate, tableLabelOrDefault(m.Table)
	case *dcpSQL.Delete:
		return actionKindDelete, tableLabelOrDefault(m.Table)
	case *dcpSQL.Raw:
		return actionKindRaw, tableLabelOrDefault(m.Table)
	default:
		return actionKindCustom, rawTableLabel
	}
}

func tableLabelOrDefault(table string) string {
	if table == "" {
		return rawTableLabel
	}
	return table
}

func estimateArgBytes(v any) int64 {
	switch val := v.(type) {
	case nil:
		return 4
	case string:
		return int64(len(val)) + 8
	case []byte:
		return int64(len(val)) + 8
	case bool, int8, uint8:
		return 4
	case int16, uint16:
		return 4
	case int32, uint32, float32:
		return 8
	case int, uint, int64, uint64, float64:
		return 16
	case time.Time:
		return 32
	default:
		return 32
	}
}

func estimateArgsSliceBytes(args []any) int64 {
	var total int64
	for _, a := range args {
		total += estimateArgBytes(a)
	}
	return total
}

func estimateModelBytes(model dcpSQL.Model) int64 {
	if model == nil {
		return 0
	}
	switch m := model.(type) {
	case *dcpSQL.Raw:
		if m == nil {
			return 0
		}
		return int64(len(m.Query)) + estimateArgsSliceBytes(m.Args) + 32
	case *dcpSQL.Insert:
		if m == nil {
			return 0
		}
		return int64(len(m.Table)+len(m.Columns)*12) + estimateArgsSliceBytes(m.Values) + 48
	case *dcpSQL.Upsert:
		if m == nil {
			return 0
		}
		return int64(len(m.Table)+len(m.Columns)*16) + estimateArgsSliceBytes(m.Values) + 64
	case *dcpSQL.Update:
		if m == nil {
			return 0
		}
		return int64(len(m.Table)+(len(m.Columns)+len(m.WhereColumns))*14) +
			estimateArgsSliceBytes(m.Values) + estimateArgsSliceBytes(m.WhereValues) + 48
	case *dcpSQL.Delete:
		if m == nil {
			return 0
		}
		return int64(len(m.Table)+len(m.KeyColumns)*12) + estimateArgsSliceBytes(m.KeyValues) + 32
	default:
		ea := model.Convert()
		if ea == nil {
			return 0
		}
		return int64(len(ea.Query)) + estimateArgsSliceBytes(ea.Args) + 32
	}
}

func compileSingleModel(dialect dcpSQL.Dialect, model dcpSQL.Model) (*dcpSQL.ExecArgs, error) {
	if model == nil {
		return nil, errors.New("sql model cannot be nil")
	}
	if dm, ok := model.(dcpSQL.DialectModel); ok {
		return dm.ConvertWithDialect(dialect)
	}
	ea := model.Convert()
	if ea == nil || strings.TrimSpace(ea.Query) == "" {
		return nil, errors.New("sql query cannot be empty")
	}
	return ea, nil
}

func sameUpsertShape(a, b *dcpSQL.Upsert) bool {
	return a.Table == b.Table &&
		a.CreatedAtColumn == b.CreatedAtColumn &&
		a.UpdatedAtColumn == b.UpdatedAtColumn &&
		slices.Equal(a.Columns, b.Columns) &&
		slices.Equal(a.ConflictColumns, b.ConflictColumns) &&
		slices.Equal(a.UpdateColumns, b.UpdateColumns)
}

func sameInsertShape(a, b *dcpSQL.Insert) bool {
	return a.Table == b.Table &&
		a.CreatedAtColumn == b.CreatedAtColumn &&
		a.UpdatedAtColumn == b.UpdatedAtColumn &&
		slices.Equal(a.Columns, b.Columns)
}

func sameDeleteShape(a, b *dcpSQL.Delete) bool {
	return a.Table == b.Table && slices.Equal(a.KeyColumns, b.KeyColumns)
}

// coalesceActions compiles a slice of SQL actions into multi-row statements for
// contiguous compatible Insert, Upsert, and Delete models while honoring maxParams
// and deduplicating repeated conflict keys inside Upsert runs (preventing PostgreSQL
// SQLSTATE 21000 errors). Statement ordering across distinct shapes/tables/kinds is
// strictly preserved.
func coalesceActions(dialect dcpSQL.Dialect, maxParams int, items []actionItem) ([]compiledStmt, error) {
	if maxParams <= 0 {
		maxParams = dialect.DefaultMaxParams()
	}
	stmts := make([]compiledStmt, 0, min(len(items), 16))
	i := 0
	for i < len(items) {
		item := items[i]
		if item.model == nil {
			i++
			continue
		}
		switch m := item.model.(type) {
		case *dcpSQL.Upsert:
			if m == nil {
				i++
				continue
			}
			nextIdx, stmt, err := coalesceUpsertRun(dialect, maxParams, items, i)
			if err != nil {
				return nil, err
			}
			stmts = append(stmts, stmt)
			i = nextIdx
		case *dcpSQL.Insert:
			if m == nil {
				i++
				continue
			}
			nextIdx, stmt, err := coalesceInsertRun(dialect, maxParams, items, i)
			if err != nil {
				return nil, err
			}
			stmts = append(stmts, stmt)
			i = nextIdx
		case *dcpSQL.Delete:
			if m == nil {
				i++
				continue
			}
			nextIdx, stmt, err := coalesceDeleteRun(dialect, maxParams, items, i)
			if err != nil {
				return nil, err
			}
			stmts = append(stmts, stmt)
			i = nextIdx
		default:
			ea, err := compileSingleModel(dialect, item.model)
			if err != nil {
				return nil, fmt.Errorf("action[%d]: %w", i, err)
			}
			kind, table := classifyModel(item.model)
			stmts = append(stmts, compiledStmt{
				execArgs:    ea,
				kind:        kind,
				table:       table,
				sourceItems: items[i : i+1],
			})
			i++
		}
	}
	return stmts, nil
}

func coalesceUpsertRun(dialect dcpSQL.Dialect, maxParams int, items []actionItem, start int) (int, compiledStmt, error) {
	first, ok := items[start].model.(*dcpSQL.Upsert)
	if !ok {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: expected *sql.Upsert, got %T", start, items[start].model)
	}
	if err := first.Validate(); err != nil {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: %w", start, err)
	}
	colCount := len(first.Columns)
	maxRows := max(maxParams/max(colCount, 1), 1)

	firstKey, hasKey := first.ConflictKey()
	if !hasKey || maxRows == 1 {
		ea, err := dcpSQL.BuildBatchUpsert(dialect, []*dcpSQL.Upsert{first})
		if err != nil {
			return start, compiledStmt{}, err
		}
		return start + 1, compiledStmt{
			execArgs:    ea,
			kind:        actionKindUpsert,
			table:       tableLabelOrDefault(first.Table),
			sourceItems: items[start : start+1],
		}, nil
	}

	rows := []*dcpSQL.Upsert{first}
	keyPos := map[string]int{firstKey: 0}
	end := start + 1

	for end < len(items) {
		cand, ok := items[end].model.(*dcpSQL.Upsert)
		if !ok || cand == nil || !sameUpsertShape(first, cand) {
			break
		}
		if err := cand.Validate(); err != nil {
			return end, compiledStmt{}, fmt.Errorf("action[%d]: %w", end, err)
		}
		ck, ckOK := cand.ConflictKey()
		if !ckOK {
			break
		}
		if prevIdx, dup := keyPos[ck]; dup {
			// Replace earlier row for the same conflict key with the latest value
			// so multi-row ON CONFLICT DO UPDATE never touches a row twice.
			rows[prevIdx] = cand
			end++
			continue
		}
		if len(rows) >= maxRows {
			break
		}
		keyPos[ck] = len(rows)
		rows = append(rows, cand)
		end++
	}

	ea, err := dcpSQL.BuildBatchUpsert(dialect, rows)
	if err != nil {
		return start, compiledStmt{}, err
	}
	return end, compiledStmt{
		execArgs:    ea,
		kind:        actionKindUpsert,
		table:       tableLabelOrDefault(first.Table),
		sourceItems: items[start:end],
	}, nil
}

func coalesceInsertRun(dialect dcpSQL.Dialect, maxParams int, items []actionItem, start int) (int, compiledStmt, error) {
	first, ok := items[start].model.(*dcpSQL.Insert)
	if !ok {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: expected *sql.Insert, got %T", start, items[start].model)
	}
	if err := first.Validate(); err != nil {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: %w", start, err)
	}
	maxRows := max(maxParams/max(len(first.Columns), 1), 1)
	rows := []*dcpSQL.Insert{first}
	end := start + 1

	for end < len(items) && len(rows) < maxRows {
		cand, ok := items[end].model.(*dcpSQL.Insert)
		if !ok || cand == nil || !sameInsertShape(first, cand) {
			break
		}
		if err := cand.Validate(); err != nil {
			return end, compiledStmt{}, fmt.Errorf("action[%d]: %w", end, err)
		}
		rows = append(rows, cand)
		end++
	}

	ea, err := dcpSQL.BuildBatchInsert(dialect, rows)
	if err != nil {
		return start, compiledStmt{}, err
	}
	return end, compiledStmt{
		execArgs:    ea,
		kind:        actionKindInsert,
		table:       tableLabelOrDefault(first.Table),
		sourceItems: items[start:end],
	}, nil
}

func coalesceDeleteRun(dialect dcpSQL.Dialect, maxParams int, items []actionItem, start int) (int, compiledStmt, error) {
	first, ok := items[start].model.(*dcpSQL.Delete)
	if !ok {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: expected *sql.Delete, got %T", start, items[start].model)
	}
	if err := first.Validate(); err != nil {
		return start, compiledStmt{}, fmt.Errorf("action[%d]: %w", start, err)
	}
	maxRows := max(maxParams/max(len(first.KeyColumns), 1), 1)
	rows := []*dcpSQL.Delete{first}
	seen := map[string]struct{}{first.DedupKey(): {}}
	end := start + 1

	for end < len(items) {
		cand, ok := items[end].model.(*dcpSQL.Delete)
		if !ok || cand == nil || !sameDeleteShape(first, cand) {
			break
		}
		if err := cand.Validate(); err != nil {
			return end, compiledStmt{}, fmt.Errorf("action[%d]: %w", end, err)
		}
		dk := cand.DedupKey()
		if _, dup := seen[dk]; dup {
			end++
			continue
		}
		if len(rows) >= maxRows {
			break
		}
		seen[dk] = struct{}{}
		rows = append(rows, cand)
		end++
	}

	ea, err := dcpSQL.BuildBatchDelete(dialect, rows)
	if err != nil {
		return start, compiledStmt{}, err
	}
	return end, compiledStmt{
		execArgs:    ea,
		kind:        actionKindDelete,
		table:       tableLabelOrDefault(first.Table),
		sourceItems: items[start:end],
	}, nil
}
