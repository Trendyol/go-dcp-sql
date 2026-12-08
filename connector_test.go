package dcpsql

import (
	"context"
	rawSql "database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Trendyol/go-dcp"
	"github.com/Trendyol/go-dcp-sql/config"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	"github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp-sql/sql/bulk"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	dcpCouchbase "github.com/Trendyol/go-dcp/couchbase"
	dcpMetadata "github.com/Trendyol/go-dcp/metadata"
	"github.com/Trendyol/go-dcp/models"
	"github.com/Trendyol/go-dcp/wrapper"
	"github.com/prometheus/client_golang/prometheus"
)

type connTestDriver struct{}

func (connTestDriver) Open(string) (driver.Conn, error) { return connTestConn{}, nil }

type connTestConn struct{}

func (connTestConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (connTestConn) Close() error                        { return nil }
func (connTestConn) Begin() (driver.Tx, error)           { return connTestTx{}, nil }
func (connTestConn) Ping(context.Context) error          { return nil }
func (connTestConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), nil
}

type connTestTx struct{}

func (connTestTx) Commit() error   { return nil }
func (connTestTx) Rollback() error { return nil }

func init() {
	rawSql.Register("dcpsql_root_test", connTestDriver{})
}

func newRootTestDB(t *testing.T) *rawSql.DB {
	t.Helper()
	db, err := rawSql.Open("dcpsql_root_test", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type fakeDcp struct {
	dcp.Dcp
	cfg          *dcpConfig.Dcp
	readyCh      chan struct{}
	startFn      func()
	closed       atomic.Int32
	commits      atomic.Int32
	eventHandler models.EventHandler
	setMd        dcpMetadata.Metadata
	collectors   []prometheus.Collector
}

func (f *fakeDcp) Start() {
	if f.startFn != nil {
		f.startFn()
	}
}

func (f *fakeDcp) Close() {
	f.closed.Add(1)
	for _, c := range f.collectors {
		if cl, ok := c.(interface{ Close() }); ok {
			cl.Close()
		}
	}
}
func (f *fakeDcp) Commit()                               { f.commits.Add(1) }
func (f *fakeDcp) WaitUntilReady() chan struct{}         { return f.readyCh }
func (f *fakeDcp) GetConfig() *dcpConfig.Dcp             { return f.cfg }
func (f *fakeDcp) GetClient() dcpCouchbase.Client        { return nil }
func (f *fakeDcp) SetEventHandler(h models.EventHandler) { f.eventHandler = h }
func (f *fakeDcp) SetMetadata(m dcpMetadata.Metadata)    { f.setMd = m }
func (f *fakeDcp) SetMetricCollectors(c ...prometheus.Collector) {
	f.collectors = append(f.collectors, c...)
}

type stubMetadata struct{}

func (*stubMetadata) Save(map[uint16]*models.CheckpointDocument, map[uint16]bool, string) error {
	return nil
}

func (*stubMetadata) Load([]uint16, string) (*wrapper.ConcurrentSwissMap[uint16, *models.CheckpointDocument], bool, error) {
	return nil, false, nil
}
func (*stubMetadata) Clear([]uint16) error { return nil }

func TestDefaultMapperScopePriorityAndAudit(t *testing.T) {
	mappings := []config.CollectionTableMapping{
		{
			Collection:      "orders",
			TableName:       "public.orders_default",
			KeyColumnName:   "id",
			ValueColumnName: "val",
		},
		{
			Collection:      "shop.orders",
			TableName:       "shop.orders_scoped",
			KeyColumnName:   "id",
			ValueColumnName: "val",
			Audit: struct {
				CreatedAtColumnName string `yaml:"createdAtColumnName" mapstructure:"createdAtColumnName"`
				UpdatedAtColumnName string `yaml:"updatedAtColumnName" mapstructure:"updatedAtColumnName"`
				Enabled             bool   `yaml:"enabled" mapstructure:"enabled"`
			}{
				Enabled:             true,
				CreatedAtColumnName: "created_at",
				UpdatedAtColumnName: "updated_at",
			},
		},
	}
	SetCollectionTableMappings(&mappings)
	t.Cleanup(func() { SetCollectionTableMappings(nil) })

	evScoped := couchbase.NewMutateEvent(nil, []byte("k1"), []byte(`{"a":1}`), "orders", time.Now(), 1, 0)
	evScoped.ScopeName = "shop"
	res := DefaultMapper(evScoped)
	if len(res) != 1 {
		t.Fatalf("expected 1 model, got %d", len(res))
	}
	u, ok := res[0].(*sql.Upsert)
	if !ok || u.Table != "shop.orders_scoped" || u.CreatedAtColumn != "created_at" || u.UpdatedAtColumn != "updated_at" {
		t.Fatalf("unexpected scoped upsert: %#v", res[0])
	}

	evDel := couchbase.NewDeleteEvent(nil, []byte("k1"), nil, "orders", time.Now(), 2, 0)
	delRes := DefaultMapper(evDel)
	if len(delRes) != 1 || delRes[0].(*sql.Delete).Table != "public.orders_default" {
		t.Fatalf("unexpected fallback delete: %#v", delRes)
	}

	if got := DefaultMapper(couchbase.Event{CollectionName: "orders"}); got != nil {
		t.Fatalf("expected nil for zero event, got %#v", got)
	}

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on missing collection mapping")
			}
		}()
		DefaultMapper(couchbase.NewMutateEvent(nil, []byte("k"), []byte("v"), "missing", time.Now(), 1, 0))
	}()
}

func TestYAMLEnvExpansionAndNewConfig(t *testing.T) {
	t.Setenv("TEST_SQL_PASS", "p#with:special\nline")
	t.Setenv("TEST_SQL_PORT", "5433")
	t.Setenv("TEST_SQL_NULL", "null")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	content := `
bucketName: mybucket
sql:
  host: localhost
  port: ${TEST_SQL_PORT}
  user: ${TEST_SQL_NULL}
  password: ${TEST_SQL_PASS}
  dbName: example
  driverName: postgres
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := newConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SQL.Port != 5433 || cfg.SQL.User != "null" || cfg.SQL.Password != "p#with:special\nline" {
		t.Fatalf("unexpected expanded config: %+v", cfg.SQL)
	}

	if _, err := newConfig((*config.Connector)(nil)); err == nil {
		t.Fatal("expected nil config error")
	}
	if _, err := newConfig(12345); err == nil {
		t.Fatal("expected invalid config type error")
	}
	if _, err := newConfig(filepath.Join(dir, "missing.yml")); err == nil {
		t.Fatal("expected missing file error")
	}
	if cp, err := normalizeCheckpointType(""); err != nil || cp != "auto" {
		t.Fatalf("expected default auto, got %q err=%v", cp, err)
	}
	if cp, err := normalizeCheckpointType("AUTO"); err != nil || cp != "auto" {
		t.Fatalf("expected auto, got %q err=%v", cp, err)
	}
	if cp, err := normalizeCheckpointType("manual"); err != nil || cp != "manual" {
		t.Fatalf("expected manual, got %q err=%v", cp, err)
	}
	if _, err := normalizeCheckpointType("bogus"); err == nil {
		t.Fatal("expected invalid checkpoint.type error")
	}
}

func TestConnectorBuilderLifecycleBatchAndFiniteDrainTimeout(t *testing.T) {
	db := newRootTestDB(t)
	cfg := &config.Connector{
		Dcp: dcpConfig.Dcp{
			BucketName: "b",
			Checkpoint: dcpConfig.Checkpoint{Type: "auto"},
			Metadata:   dcpConfig.Metadata{Type: "custom-external"},
		},
		SQL: config.SQL{
			DriverName: "postgres",
			CollectionTableMapping: []config.CollectionTableMapping{
				{Collection: "_default", TableName: "public.docs", KeyColumnName: "id", ValueColumnName: "val"},
			},
		},
	}

	// Builder value-receiver immutability + SetMetadata/SetMetadataFunc mutual override.
	base := NewConnectorBuilder(cfg).
		SetDB(db).
		SetLogger(slog.Default()).
		SetMetricCollectors(prometheus.NewCounter(prometheus.CounterOpts{Name: "custom_test_total"})).
		SetMetadata(&stubMetadata{}).
		SetMetadataFunc(func(dcpCouchbase.Client) dcpMetadata.Metadata { return &stubMetadata{} })
	if base.md != nil || base.mdFunc == nil {
		t.Fatal("expected SetMetadataFunc to clear md")
	}
	withMd := base.SetMetadata(&stubMetadata{}).
		SetBatchMapper(func(*models.Batch) [][]sql.Model { return nil }).
		SetSinkResponseHandler(nil)
	if withMd.md == nil || withMd.mdFunc != nil || base.md != nil || withMd.batchMapper == nil {
		t.Fatal("expected SetMetadata/SetBatchMapper to update copy without mutating previous builder value")
	}

	// DefaultMapper requires at least one mapping.
	emptyCfg := &config.Connector{SQL: config.SQL{DriverName: "postgres"}}
	if _, err := NewConnectorBuilder(emptyCfg).SetDB(db).Build(); err == nil {
		t.Fatal("expected error when DefaultMapper has no mappings")
	}
	if _, err := NewConnectorBuilder(emptyCfg).SetDB(db).SetMapper(nil).Build(); err == nil {
		t.Fatal("expected error when explicit mapper is nil")
	}

	// Full newConnector flow via fakeDcp verifies Checkpoint.Type defaults/normalizes to auto
	// (leaving go-dcp's native checkpoint.interval untouched) and non-builtin metadata type
	// substitutes to noop.
	var gotDcpCfg *dcpConfig.Dcp
	started := make(chan struct{})
	releaseStart := make(chan struct{})
	fd := &fakeDcp{
		readyCh: make(chan struct{}),
		startFn: func() {
			close(started)
			<-releaseStart
		},
	}
	connIface, err := newConnector(cfg, connectorOptions{
		db:               db,
		useDefaultMapper: true,
		md:               &stubMetadata{},
		newDcpClientFn: func(dc *dcpConfig.Dcp, _ *config.Connector, _ int64, _ *connector, _ connectorOptions) (dcp.Dcp, error) {
			gotDcpCfg = dc
			fd.cfg = dc
			return fd, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotDcpCfg.Checkpoint.Type != "auto" {
		t.Fatalf("expected checkpoint.type=auto before NewBatchDcp, got %q", gotDcpCfg.Checkpoint.Type)
	}
	if gotDcpCfg.Checkpoint.Interval != 0 {
		t.Fatalf("expected go-dcp default checkpoint.interval (unset), got %v", gotDcpCfg.Checkpoint.Interval)
	}
	if gotDcpCfg.Metadata.Type != dcpConfig.MetadataTypeNoop {
		t.Fatalf("expected noop metadata bridge for custom metadata, got %q", gotDcpCfg.Metadata.Type)
	}
	if connIface.GetSQLClient() != db {
		t.Fatal("expected GetSQLClient to return injected DB")
	}
	if connIface.GetDcpClient() != nil {
		t.Fatal("expected fakeDcp GetClient to return nil")
	}
	conn := connIface.(*connector)

	// Exercise DcpEventHandler rebalance & stream hooks.
	h := fd.eventHandler.(*DcpEventHandler)
	h.BeforeRebalanceStart()
	h.AfterRebalanceStart()
	h.BeforeRebalanceEnd()
	h.AfterRebalanceEnd()
	h.BeforeStreamStart()
	h.AfterStreamStart()
	h.BeforeStreamStop()
	h.AfterStreamStop()
	h.BeforeStreamStart() // reset stopping=false before handleBatch
	(*DcpEventHandler)(nil).BeforeRebalanceStart()

	// Exercise handleBatch with DefaultMapper across mutation, deletion, expiration, unknown kind.
	if err := conn.handleBatch(&models.Batch{
		Items: []models.BatchItem{
			{Kind: models.BatchEventMutation, CollectionName: "_default", Key: []byte("k1"), Value: []byte("v1"), EventTime: time.Now()},
			{Kind: models.BatchEventDeletion, CollectionName: "_default", Key: []byte("k2"), Value: []byte("delbody"), EventTime: time.Now()},
			{Kind: models.BatchEventExpiration, CollectionName: "_default", Key: []byte("k3"), EventTime: time.Now()},
			{Kind: models.BatchEventKind(99), CollectionName: "_default", Key: []byte("k4")},
		},
	}); err != nil {
		t.Fatal(err)
	}
	conn.bulk.Drain()
	snap := conn.bulk.SnapshotMetrics()
	if snap.BulkRequestSuccessTotal != 1 || snap.StmtUpsertTotal != 1 || snap.StmtDeleteTotal != 1 {
		t.Fatalf("unexpected metrics after handleBatch: success=%d upsert=%d delete=%d",
			snap.BulkRequestSuccessTotal, snap.StmtUpsertTotal, snap.StmtDeleteTotal)
	}

	// Custom Mapper receives event.DB, ScopeName, SeqNo, RevNo, deletion body.
	var gotDB *rawSql.DB
	var gotScope string
	var gotSeq uint64
	var gotDelBody string
	var mu sync.Mutex
	conn.useDefaultMapper = false
	conn.mapper = func(e couchbase.Event) []sql.Model {
		mu.Lock()
		gotDB = e.DB
		gotScope = e.ScopeName
		gotSeq = e.SeqNo
		if e.IsDeleted {
			gotDelBody = string(e.Value)
		}
		mu.Unlock()
		return nil
	}
	if err := conn.handleBatch(&models.Batch{
		Items: []models.BatchItem{{
			Kind:           models.BatchEventDeletion,
			ScopeName:      "shop",
			CollectionName: "orders",
			Key:            []byte("d1"),
			Value:          []byte("xattr-body"),
			Offset:         models.EventOffset{SeqNo: 77},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if gotDB != db || gotScope != "shop" || gotSeq != 77 || gotDelBody != "xattr-body" {
		t.Fatalf("unexpected custom mapper event metadata: db=%v scope=%q seq=%d body=%q", gotDB, gotScope, gotSeq, gotDelBody)
	}

	// BatchMapper receives isolated view and records metrics even on panic.
	conn.batchMapper = func(view *models.Batch) [][]sql.Model {
		view.Items[0].Key = []byte("mutated")
		return [][]sql.Model{{&sql.Raw{Query: "SELECT 1"}}, {&sql.Raw{Query: "SELECT 2"}}}
	}
	origKey := []byte("orig")
	_ = conn.handleBatch(&models.Batch{
		Items: []models.BatchItem{{Kind: models.BatchEventMutation, CollectionName: "_default", Key: origKey}},
	})
	if string(origKey) != "orig" {
		t.Fatal("batchMapper mutated caller key")
	}

	// Start / Close lifecycle.
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn.Start()
	}()
	<-started
	conn.Start() // no-op second Start
	close(releaseStart)
	conn.Close()
	conn.Close() // idempotent
	<-done

	// Closed connector skips batchMapper completely.
	calledAfterClose := false
	conn.batchMapper = func(*models.Batch) [][]sql.Model { calledAfterClose = true; return nil }
	_ = conn.handleBatch(&models.Batch{Items: []models.BatchItem{{Kind: models.BatchEventMutation}}})
	if calledAfterClose {
		t.Fatal("expected handleBatch to skip batchMapper when closed")
	}

	// Finite mode Start() panics if drainTimedOut fired without explicit Close().
	finCfg := &config.Connector{
		Dcp: dcpConfig.Dcp{Dcp: dcpConfig.ExternalDcp{Mode: dcpConfig.DcpModeFinite}},
		SQL: config.SQL{DriverName: "postgres"},
	}
	finCfg.ApplyDefaults()
	finBulk, err := bulk.NewBulkWithOptions(finCfg, nil, bulk.Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	finConn := &connector{
		dcp:    &fakeDcp{readyCh: make(chan struct{})},
		config: finCfg,
		bulk:   finBulk,
	}
	finConn.drainTimedOut.Store(true)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on finite-mode drain timeout")
			}
		}()
		finConn.Start()
	}()

	// Nil receiver guards.
	var nilC *connector
	nilC.Start()
	nilC.Close()
	if nilC.GetDcpClient() != nil || nilC.GetSQLClient() != nil {
		t.Fatal("expected nil getters on nil connector")
	}
	printConfiguration(config.SQL{Password: "secret", DSN: "postgres://u:secret@h:5432/db"})
	if strings.Contains((config.SQL{Password: "secret"}).String(), "secret") {
		t.Fatal("password leaked")
	}
}
