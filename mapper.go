package dcpsql

import (
	"fmt"
	"strings"
	"sync"

	"github.com/Trendyol/go-dcp-sql/config"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	"github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp/models"
)

// Mapper translates a single Couchbase DCP event into zero or more SQL actions.
type Mapper func(event couchbase.Event) []sql.Model

// BatchMapper translates an owned micro-batch of DCP events at once.
// Returned outer slice entries map 1:1 to batch.Items by index; nil/empty inner
// slices or a shorter outer slice skip those items. Callers must treat batch.Items
// as read-only and must not call batch.Ack or batch.Commit directly.
type BatchMapper func(batch *models.Batch) [][]sql.Model

type compiledMapping struct {
	tableName       string
	columns         []string
	conflictColumns []string
	updateColumns   []string
	createdAtCol    string
	updatedAtCol    string
}

type mappingIndex struct {
	byCollection map[string]compiledMapping
	hasQualified bool
}

func newMappingIndex(mappings []config.CollectionTableMapping) *mappingIndex {
	idx := &mappingIndex{
		byCollection: make(map[string]compiledMapping, len(mappings)),
	}
	for _, m := range mappings {
		cm := compiledMapping{
			tableName:       m.TableName,
			columns:         []string{m.KeyColumnName, m.ValueColumnName},
			conflictColumns: []string{m.KeyColumnName},
			updateColumns:   []string{m.ValueColumnName},
		}
		if m.Audit.Enabled {
			cm.createdAtCol = m.Audit.CreatedAtColumnName
			cm.updatedAtCol = m.Audit.UpdatedAtColumnName
		}
		if strings.ContainsRune(m.Collection, '.') {
			idx.hasQualified = true
		}
		idx.byCollection[m.Collection] = cm
	}
	return idx
}

func (idx *mappingIndex) lookup(scopeName, collectionName string) (compiledMapping, bool) {
	if idx == nil || len(idx.byCollection) == 0 {
		return compiledMapping{}, false
	}
	if idx.hasQualified && scopeName != "" {
		if m, ok := idx.byCollection[scopeName+"."+collectionName]; ok {
			return m, true
		}
	}
	m, ok := idx.byCollection[collectionName]
	return m, ok
}

func (idx *mappingIndex) mapEvent(event couchbase.Event) []sql.Model {
	if !event.IsMutated && !event.IsDeleted && !event.IsExpired {
		return nil
	}
	mapping, ok := idx.lookup(event.ScopeName, event.CollectionName)
	if !ok {
		if event.ScopeName != "" {
			panic(fmt.Sprintf("no mapping found for collection: %s.%s", event.ScopeName, event.CollectionName))
		}
		panic("no mapping found for collection: " + event.CollectionName)
	}
	if event.IsMutated {
		return []sql.Model{buildUpsertModel(mapping, event)}
	}
	return []sql.Model{buildDeleteModel(mapping, event)}
}

var (
	globalMappingsMu sync.RWMutex
	globalMappings   *mappingIndex
)

// SetCollectionTableMappings updates the package-level mapping table used by
// direct calls to DefaultMapper. Connectors built via ConnectorBuilder keep an
// isolated per-connector copy so multiple connectors can coexist safely.
func SetCollectionTableMappings(mappings *[]config.CollectionTableMapping) {
	globalMappingsMu.Lock()
	defer globalMappingsMu.Unlock()
	if mappings == nil {
		globalMappings = nil
		return
	}
	globalMappings = newMappingIndex(*mappings)
}

// DefaultMapper maps mutations to typed sql.Upsert actions and deletions/expirations
// to typed sql.Delete actions using configured collectionTableMapping rules so the
// bulk processor can automatically coalesce contiguous rows into multi-row statements.
func DefaultMapper(event couchbase.Event) []sql.Model {
	globalMappingsMu.RLock()
	idx := globalMappings
	globalMappingsMu.RUnlock()
	return idx.mapEvent(event)
}

func buildUpsertModel(mapping compiledMapping, event couchbase.Event) *sql.Upsert {
	keyStr := string(event.Key)
	return &sql.Upsert{
		Table:           mapping.tableName,
		Columns:         mapping.columns,
		Values:          []any{keyStr, string(event.Value)},
		ConflictColumns: mapping.conflictColumns,
		UpdateColumns:   mapping.updateColumns,
		CreatedAtColumn: mapping.createdAtCol,
		UpdatedAtColumn: mapping.updatedAtCol,
		Key:             keyStr,
	}
}

func buildDeleteModel(mapping compiledMapping, event couchbase.Event) *sql.Delete {
	keyStr := string(event.Key)
	return &sql.Delete{
		Table:      mapping.tableName,
		KeyColumns: mapping.conflictColumns,
		KeyValues:  []any{keyStr},
		Key:        keyStr,
	}
}
