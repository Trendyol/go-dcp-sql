package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dcpsql "github.com/Trendyol/go-dcp-sql"
	"github.com/Trendyol/go-dcp-sql/config"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	dcpSQL "github.com/Trendyol/go-dcp-sql/sql"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	"github.com/Trendyol/go-dcp/models"
)

func newAuditMapping(collection, table, keyCol, valCol string) config.CollectionTableMapping {
	m := config.CollectionTableMapping{
		Collection:      collection,
		TableName:       table,
		KeyColumnName:   keyCol,
		ValueColumnName: valCol,
	}
	m.Audit.Enabled = true
	m.Audit.CreatedAtColumnName = "created_at"
	m.Audit.UpdatedAtColumnName = "updated_at"
	return m
}

func TestTravelSampleIngestionAndMetrics(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	truncateTable(t, db, "public.example_table")

	port := pickFreePort(t)
	cfg := baseLiveConfig(env, "dcp-test", uniqueName("grp-travel"), port, config.SQL{
		BatchSizeLimit:      1000,
		BatchTickerDuration: 250 * time.Millisecond,
		ConcurrentRequest:   4,
		CollectionTableMapping: []config.CollectionTableMapping{
			newAuditMapping("_default", "public.example_table", "id", "name"),
		},
	})

	conn, err := dcpsql.NewConnectorBuilder(cfg).Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	start := time.Now()
	stop := startConnectorAsync(t, conn)

	const wantDocs = 31591
	waitFor(t, 2*time.Minute, "31591 travel-sample rows in postgres", func() bool {
		return queryCount(t, db, "public.example_table") == wantDocs
	})
	elapsed := time.Since(start)
	t.Logf("ingested %d travel-sample docs into postgres in %v (%.1f docs/s)",
		wantDocs, elapsed.Round(time.Millisecond), float64(wantDocs)/elapsed.Seconds())

	// Verify audit timestamps were populated by DefaultMapper.
	var withAudit int
	if err := db.QueryRowContext(
		context.Background(),
		"SELECT COUNT(*) FROM public.example_table WHERE created_at IS NOT NULL AND updated_at IS NOT NULL",
	).Scan(&withAudit); err != nil || withAudit != wantDocs {
		t.Fatalf("expected %d rows with audit timestamps, got %d (err=%v)", wantDocs, withAudit, err)
	}

	var metricsBody string
	waitFor(t, 15*time.Second, "/metrics populated", func() bool {
		body, mErr := fetchMetrics(port)
		if mErr != nil {
			return false
		}
		metricsBody = body
		return strings.Contains(body, "cbgo_sql_connector_action_total")
	})

	for _, want := range []string{
		"cbgo_sql_connector_latency_ms_current",
		"cbgo_sql_connector_latency_seconds_bucket",
		"cbgo_sql_connector_bulk_request_process_latency_ms_current",
		"cbgo_sql_connector_bulk_request_duration_seconds_bucket",
		"cbgo_sql_connector_mapper_duration_seconds_bucket",
		"cbgo_sql_connector_batch_size_current",
		"cbgo_sql_connector_batch_byte_size_current",
		"cbgo_sql_connector_batch_in_flight_current",
		"cbgo_sql_connector_pipeline_pending_acks_current",
		"cbgo_sql_connector_last_flush_timestamp_seconds",
		"cbgo_sql_connector_db_open_connections_current",
		"cbgo_sql_connector_db_in_use_connections_current",
		"cbgo_sql_connector_db_idle_connections_current",
		"cbgo_sql_connector_db_wait_count_total",
		"cbgo_sql_connector_db_wait_duration_seconds_total",
		"cbgo_sql_connector_bulk_request_total",
		"cbgo_sql_connector_batch_flush_total",
		"cbgo_sql_connector_bulk_retry_total",
		"cbgo_sql_connector_sql_statement_total",
		"cbgo_sql_connector_rows_affected_total",
		"cbgo_sql_connector_exec_error_total",
		"cbgo_sql_connector_fallback_isolation_total",
		"cbgo_sql_connector_event_skipped_total",
		"cbgo_sql_connector_pipeline_slot_wait_total",
		"cbgo_sql_connector_pipeline_key_conflict_wait_total",
		"cbgo_sql_connector_action_total",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("expected metric %q in /metrics output", want)
		}
	}
	stop()
}

func TestLiveMutationHotKeyUpdateDeletionExpirationAndMultiScope(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	truncateTable(t, db, "public.live_docs")
	truncateTable(t, db, "public.shop_orders")

	cfg := baseLiveConfig(env, "live-test", uniqueName("grp-live"), pickFreePort(t), config.SQL{
		BatchSizeLimit:      50,
		BatchTickerDuration: 150 * time.Millisecond,
		ConcurrentRequest:   4,
		CollectionTableMapping: []config.CollectionTableMapping{
			newAuditMapping("_default", "public.live_docs", "id", "payload"),
			newAuditMapping("shop.orders", "public.shop_orders", "id", "payload"),
		},
	})
	cfg.Dcp.Scopes = []dcpConfig.ScopeFilter{
		{Name: "_default", Collections: []string{"_default"}},
		{Name: "shop", Collections: []string{"orders"}},
	}

	conn, err := dcpsql.NewConnectorBuilder(cfg).Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	stop := startConnectorAsync(t, conn)

	agent := newCBAgent(t, env, "live-test")
	agent.upsert(t, "_default", "_default", "doc-keep", []byte(`{"v":1}`), 0)
	agent.upsert(t, "_default", "_default", "doc-del", []byte(`{"v":1}`), 0)
	agent.upsert(t, "_default", "_default", "doc-exp", []byte(`{"v":1}`), 2)
	agent.upsert(t, "shop", "orders", "ord-1", []byte(`{"total":42}`), 0)

	waitFor(t, 45*time.Second, "initial rows in live_docs and shop_orders", func() bool {
		return queryCount(t, db, "public.live_docs") == 3 && queryCount(t, db, "public.shop_orders") == 1
	})

	var origCreated time.Time
	if err := db.QueryRowContext(context.Background(), "SELECT created_at FROM public.live_docs WHERE id = 'doc-keep'").Scan(&origCreated); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)

	// Rapid hot-key updates test ON CONFLICT duplicate-key deduplication (no SQLSTATE 21000).
	for i := 2; i <= 10; i++ {
		agent.upsert(t, "_default", "_default", "doc-keep", fmt.Appendf(nil, `{"v":%d}`, i), 0)
	}
	waitFor(t, 30*time.Second, "hot key reaches v=10", func() bool {
		var payload string
		_ = db.QueryRowContext(context.Background(), "SELECT payload FROM public.live_docs WHERE id = 'doc-keep'").Scan(&payload)
		return payload == `{"v":10}`
	})
	var afterCreated, afterUpdated time.Time
	if err := db.QueryRowContext(
		context.Background(),
		"SELECT created_at, updated_at FROM public.live_docs WHERE id = 'doc-keep'",
	).Scan(&afterCreated, &afterUpdated); err != nil {
		t.Fatal(err)
	}
	if !afterCreated.Equal(origCreated) || afterUpdated.Before(origCreated) {
		t.Fatalf("audit timestamps violated: origCreated=%v afterCreated=%v afterUpdated=%v", origCreated, afterCreated, afterUpdated)
	}

	// Delete doc-del and wait for doc-exp TTL expiry.
	agent.remove(t, "_default", "_default", "doc-del")
	waitFor(t, 45*time.Second, "doc-del and doc-exp removed", func() bool {
		agent.touchLazyExpiry("_default", "_default", "doc-exp")
		return queryCount(t, db, "public.live_docs") == 1
	})
	stop()
}

func TestTypedModelsBatchMapperFanOutAndYAMLEnvExpansion(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	truncateTable(t, db, "public.live_docs")
	truncateTable(t, db, "public.shop_orders")

	t.Setenv("IT_PG_PASS", env.pgPass)
	t.Setenv("IT_PG_PORT", strconv.Itoa(int(env.pgPort)))
	t.Setenv("IT_CB_PASS", env.cbPass)

	ymlPath := filepath.Join(t.TempDir(), "config.yml")
	yml := fmt.Sprintf(`
hosts:
  - %s
username: %s
password: ${IT_CB_PASS}
bucketName: live-test
rollbackMitigation:
  disabled: true
api:
  port: %d
dcp:
  group:
    name: %s
    membership:
      type: static
      memberNumber: 1
      totalMembers: 1
metadata:
  type: couchbase
  readOnly: true
  config:
    bucket: checkpoint-bucket-name
    scope: _default
    collection: _default
sql:
  host: %s
  port: ${IT_PG_PORT}
  user: %s
  password: ${IT_PG_PASS}
  dbName: %s
  driverName: postgres
  batchSizeLimit: 100
  batchTickerDuration: 100ms
  batchCommitTickerDuration: 0s
  concurrentRequest: 2
`, env.cbHost, env.cbUser, pickFreePort(t), uniqueName("grp-batch"), env.pgHost, env.pgUser, env.pgDB)
	if err := os.WriteFile(ymlPath, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	// Fan out each mutation into both live_docs (typed Upsert) and shop_orders (Raw SQL) in one batch transaction.
	conn, err := dcpsql.NewConnectorBuilder(ymlPath).
		SetBatchMapper(func(batch *models.Batch) [][]dcpSQL.Model {
			out := make([][]dcpSQL.Model, len(batch.Items))
			for i := range batch.Items {
				it := &batch.Items[i]
				if it.Kind != models.BatchEventMutation {
					continue
				}
				k := string(it.Key)
				v := string(it.Value)
				u := dcpSQL.NewUpsert("public.live_docs", []string{"id", "payload"}, []any{k, v}, []string{"id"})
				u.Key = k
				raw := &dcpSQL.Raw{
					Query: "INSERT INTO public.shop_orders (id, payload) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET payload = EXCLUDED.payload",
					Args:  []any{k, v},
					Table: "public.shop_orders",
					Key:   "ord:" + k,
				}
				out[i] = []dcpSQL.Model{u, raw}
			}
			return out
		}).
		Build()
	if err != nil {
		t.Fatalf("Build from YAML: %v", err)
	}
	if conn.GetSQLClient() == nil {
		t.Fatal("expected non-nil GetSQLClient()")
	}
	stop := startConnectorAsync(t, conn)

	agent := newCBAgent(t, env, "live-test")
	for i := range 20 {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("fan-%02d", i), fmt.Appendf(nil, `{"i":%d}`, i), 0)
	}
	waitFor(t, 45*time.Second, "20 fan-out rows in both tables", func() bool {
		return queryCount(t, db, "public.live_docs") == 20 && queryCount(t, db, "public.shop_orders") == 20
	})
	stop()
}

type recordingHandler struct {
	mu      sync.Mutex
	okCnt   atomic.Int32
	errKeys []string
}

func (*recordingHandler) OnInit(*dcpSQL.SinkResponseHandlerInitContext) {}
func (h *recordingHandler) OnSuccess(*dcpSQL.SinkResponseHandlerContext) {
	h.okCnt.Add(1)
}

func (h *recordingHandler) OnError(ctx *dcpSQL.SinkResponseHandlerContext) {
	h.mu.Lock()
	if u, ok := ctx.Model.(*dcpSQL.Upsert); ok {
		h.errKeys = append(h.errKeys, u.Key)
	}
	h.mu.Unlock()
}

func TestSinkResponseHandlerRowLevelIsolation(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	truncateTable(t, db, "public.constrained_docs")

	agent := newCBAgent(t, env, "live-test")
	for i := range 10 {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("good-%02d", i), []byte("OK"), 0)
	}
	agent.upsert(t, "_default", "_default", "bad-row", []byte("INVALID"), 0)

	handler := &recordingHandler{}
	cfg := baseLiveConfig(env, "live-test", uniqueName("grp-handler"), pickFreePort(t), config.SQL{
		BatchSizeLimit:      50,
		BatchTickerDuration: 200 * time.Millisecond,
		ConcurrentRequest:   1,
	})
	conn, err := dcpsql.NewConnectorBuilder(cfg).
		SetMapper(func(e couchbase.Event) []dcpSQL.Model {
			if e.DB == nil || !e.IsMutated {
				return nil
			}
			k := string(e.Key)
			u := dcpSQL.NewUpsert("public.constrained_docs", []string{"id", "payload"}, []any{k, string(e.Value)}, []string{"id"})
			u.Key = k
			return []dcpSQL.Model{u}
		}).
		SetSinkResponseHandler(handler).
		Build()
	if err != nil {
		t.Fatal(err)
	}
	stop := startConnectorAsync(t, conn)

	waitFor(t, 45*time.Second, "10 valid rows committed and 1 invalid isolated", func() bool {
		handler.mu.Lock()
		errLen := len(handler.errKeys)
		handler.mu.Unlock()
		return queryCount(t, db, "public.constrained_docs") == 10 && errLen == 1
	})
	handler.mu.Lock()
	if handler.errKeys[0] != "bad-row" {
		t.Fatalf("expected bad-row in OnError, got %v", handler.errKeys)
	}
	handler.mu.Unlock()
	stop()
}

func TestFiniteModeAndCouchbaseCheckpointResume(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	cbFlushBucket(t, env, "checkpoint-bucket-name")
	truncateTable(t, db, "public.live_docs")

	agent := newCBAgent(t, env, "live-test")
	for i := range 25 {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("fin-%02d", i), []byte(`{"p":1}`), 0)
	}

	groupName := uniqueName("grp-finite")
	runFinite := func() {
		cfg := baseLiveConfig(env, "live-test", groupName, pickFreePort(t), config.SQL{
			BatchSizeLimit:    100,
			ConcurrentRequest: 2,
			CollectionTableMapping: []config.CollectionTableMapping{
				newAuditMapping("_default", "public.live_docs", "id", "payload"),
			},
		})
		cfg.Dcp.Dcp.Mode = dcpConfig.DcpModeFinite
		cfg.Dcp.Metadata.ReadOnly = false

		conn, err := dcpsql.NewConnectorBuilder(cfg).Build()
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			conn.Start()
		}()
		select {
		case <-done:
		case <-time.After(60 * time.Second):
			conn.Close()
			t.Fatal("finite connector did not complete within 60s")
		}
		conn.Close()
	}

	runFinite()
	if got := queryCount(t, db, "public.live_docs"); got != 25 {
		t.Fatalf("phase 1 expected 25 rows, got %d", got)
	}

	// Phase 2: update 5 docs + insert 10 new docs and resume from saved Couchbase checkpoints.
	for i := range 5 {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("fin-%02d", i), []byte(`{"p":2}`), 0)
	}
	for i := 25; i < 35; i++ {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("fin-%02d", i), []byte(`{"p":2}`), 0)
	}
	runFinite()
	if got := queryCount(t, db, "public.live_docs"); got != 35 {
		t.Fatalf("phase 2 expected 35 rows, got %d", got)
	}
	var p2Count int
	if err := db.QueryRowContext(
		context.Background(),
		`SELECT COUNT(*) FROM public.live_docs WHERE payload = '{"p":2}'`,
	).Scan(&p2Count); err != nil || p2Count != 15 {
		t.Fatalf("expected 15 phase-2 rows, got %d (err=%v)", p2Count, err)
	}
}

func TestTwoPodCouchbaseMembershipRebalance(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	cbFlushBucket(t, env, "checkpoint-bucket-name")
	truncateTable(t, db, "public.live_docs")

	groupName := uniqueName("grp-rebal")
	mkPod := func() dcpsql.Connector {
		cfg := baseLiveConfig(env, "live-test", groupName, pickFreePort(t), config.SQL{
			BatchSizeLimit:    100,
			ConcurrentRequest: 2,
			CollectionTableMapping: []config.CollectionTableMapping{
				newAuditMapping("_default", "public.live_docs", "id", "payload"),
			},
		})
		cfg.Dcp.Metadata.ReadOnly = false
		cfg.Dcp.Dcp.Group.Membership = dcpConfig.DCPGroupMembership{
			Type:           "couchbase",
			RebalanceDelay: 500 * time.Millisecond,
		}
		c, err := dcpsql.NewConnectorBuilder(cfg).Build()
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	stop1 := startConnectorAsync(t, mkPod())
	stop2 := startConnectorAsync(t, mkPod())

	agent := newCBAgent(t, env, "live-test")
	for i := range 60 {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("reb-%03d", i), []byte(`{"w":1}`), 0)
	}
	waitFor(t, 60*time.Second, "60 rows across 2 pods", func() bool {
		return queryCount(t, db, "public.live_docs") == 60
	})

	stop2()
	for i := 60; i < 100; i++ {
		agent.upsert(t, "_default", "_default", fmt.Sprintf("reb-%03d", i), []byte(`{"w":2}`), 0)
	}
	waitFor(t, 60*time.Second, "100 rows after pod-2 leaves", func() bool {
		return queryCount(t, db, "public.live_docs") == 100
	})
	stop1()
}

func TestBoundedShutdownWhenSQLBlocked(t *testing.T) {
	env := loadTestEnv()
	waitForStack(t, env)
	db := openPG(t, env)
	cbFlushBucket(t, env, "live-test")
	truncateTable(t, db, "public.live_docs")

	// Hold an exclusive table lock so the connector's INSERT blocks until canceled.
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(context.Background(), "LOCK TABLE public.live_docs IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}

	cfg := baseLiveConfig(env, "live-test", uniqueName("grp-lock"), pickFreePort(t), config.SQL{
		BatchSizeLimit:      10,
		BatchTickerDuration: 50 * time.Millisecond,
		QueryTimeout:        60 * time.Second,
		ConcurrentRequest:   2,
		CollectionTableMapping: []config.CollectionTableMapping{
			newAuditMapping("_default", "public.live_docs", "id", "payload"),
		},
	})
	conn, err := dcpsql.NewConnectorBuilder(cfg).Build()
	if err != nil {
		t.Fatal(err)
	}
	stop := startConnectorAsync(t, conn)

	agent := newCBAgent(t, env, "live-test")
	agent.upsert(t, "_default", "_default", "blocked-1", []byte(`{"x":1}`), 0)
	time.Sleep(400 * time.Millisecond)

	closeStart := time.Now()
	stop()
	closeDur := time.Since(closeStart)
	// Bounded shutdown timer cancels reqCtx after 15s (far earlier than 60s QueryTimeout).
	if closeDur > 25*time.Second {
		t.Fatalf("expected bounded shutdown <= 25s, took %v", closeDur)
	}
}
