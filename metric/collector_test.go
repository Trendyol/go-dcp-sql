package metric

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Trendyol/go-dcp-sql/config"
	dcpSQL "github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp-sql/sql/bulk"
	"github.com/prometheus/client_golang/prometheus"
)

type noopDriver struct{}

func (noopDriver) Open(string) (driver.Conn, error) { return noopConn{}, nil }

type noopConn struct{}

func (noopConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (noopConn) Close() error                        { return nil }
func (noopConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func init() {
	sql.Register("dcpsql_metric_noop", noopDriver{})
}

func TestCollectorPedanticRegistrationAndNames(t *testing.T) {
	db, err := sql.Open("dcpsql_metric_noop", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	off := false
	cfg := &config.Connector{
		SQL: config.SQL{
			DriverName:  "postgres",
			PingOnStart: &off,
		},
	}
	cfg.ApplyDefaults()
	b, err := bulk.NewBulkWithOptions(cfg, nil, bulk.Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Record sample event to verify action/event metrics pass pedantic check cleanly.
	b.RecordSkippedEvents(1)
	b.RecordMapperDuration(time.Millisecond)
	_ = dcpSQL.DialectPostgres

	c := NewMetricCollector(b)
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatalf("pedantic register failed: %v", err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("pedantic gather failed: %v", err)
	}
	found := make(map[string]bool, len(mfs))
	for _, mf := range mfs {
		found[mf.GetName()] = true
	}

	for _, name := range []string{
		"cbgo_sql_connector_latency_ms_current",
		"cbgo_sql_connector_latency_seconds",
		"cbgo_sql_connector_bulk_request_process_latency_ms_current",
		"cbgo_sql_connector_bulk_request_duration_seconds",
		"cbgo_sql_connector_mapper_duration_seconds",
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
	} {
		if !found[name] {
			t.Fatalf("expected metric %q in gathered families", name)
		}
	}
}

func TestCollectorNilAndInvalidMetricGuards(t *testing.T) {
	var nilC *Collector
	descCh := make(chan *prometheus.Desc, 8)
	nilC.Describe(descCh)
	if len(descCh) != 0 {
		t.Fatal("expected 0 descriptors from nil collector")
	}
	mCh := make(chan prometheus.Metric, 8)
	nilC.Collect(mCh)
	(&Collector{}).Collect(mCh)

	d := newDesc("test", "cnt", "help")
	emitConstMetric(mCh, nil, prometheus.CounterValue, 1)
	emitConstMetric(mCh, d, prometheus.CounterValue, -1)
	emitConstMetric(mCh, d, prometheus.CounterValue, math.NaN())
	emitConstMetric(mCh, d, prometheus.CounterValue, math.Inf(1))
	emitConstMetric(mCh, d, prometheus.CounterValue, 1, "bad-extra-label")

	hd := newDesc("test", "hist", "help")
	emitConstHistogram(mCh, nil, bulk.HistogramSnapshot{})
	emitConstHistogram(mCh, hd, bulk.HistogramSnapshot{Sum: math.NaN()})
	emitConstHistogram(mCh, hd, bulk.HistogramSnapshot{Sum: math.Inf(1)})
	emitConstHistogram(mCh, hd, bulk.HistogramSnapshot{Sum: -1})
	if len(mCh) != 0 {
		t.Fatalf("expected invalid metrics skipped, got %d", len(mCh))
	}
}
