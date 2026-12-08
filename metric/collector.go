package metric

import (
	"math"

	"github.com/Trendyol/go-dcp-sql/sql/bulk"
	"github.com/Trendyol/go-dcp/helpers"
	"github.com/Trendyol/go-dcp/logger"
	"github.com/prometheus/client_golang/prometheus"
)

// Collector exposes Prometheus metrics for go-dcp-sql bulk execution and DB pooling.
type Collector struct {
	bulk *bulk.Bulk

	processLatency               *prometheus.Desc
	processLatencySeconds        *prometheus.Desc
	bulkRequestProcessLatency    *prometheus.Desc
	bulkRequestDurationSeconds   *prometheus.Desc
	mapperDurationSeconds        *prometheus.Desc
	batchSize                    *prometheus.Desc
	batchByteSize                *prometheus.Desc
	batchInFlight                *prometheus.Desc
	pipelinePendingAcks          *prometheus.Desc
	lastFlushTimestampSeconds    *prometheus.Desc
	dbOpenConnections            *prometheus.Desc
	dbInUseConnections           *prometheus.Desc
	dbIdleConnections            *prometheus.Desc
	dbWaitCountTotal             *prometheus.Desc
	dbWaitDurationSecondsTotal   *prometheus.Desc
	bulkRequestTotal             *prometheus.Desc
	batchFlushTotal              *prometheus.Desc
	bulkRetryTotal               *prometheus.Desc
	sqlStatementTotal            *prometheus.Desc
	rowsAffectedTotal            *prometheus.Desc
	execErrorTotal               *prometheus.Desc
	fallbackIsolationTotal       *prometheus.Desc
	eventSkippedTotal            *prometheus.Desc
	pipelineSlotWaitTotal        *prometheus.Desc
	pipelineKeyConflictWaitTotal *prometheus.Desc
	actionTotal                  *prometheus.Desc
}

func (s *Collector) Describe(ch chan<- *prometheus.Desc) {
	if s == nil {
		return
	}
	for _, d := range []*prometheus.Desc{
		s.processLatency,
		s.processLatencySeconds,
		s.bulkRequestProcessLatency,
		s.bulkRequestDurationSeconds,
		s.mapperDurationSeconds,
		s.batchSize,
		s.batchByteSize,
		s.batchInFlight,
		s.pipelinePendingAcks,
		s.lastFlushTimestampSeconds,
		s.dbOpenConnections,
		s.dbInUseConnections,
		s.dbIdleConnections,
		s.dbWaitCountTotal,
		s.dbWaitDurationSecondsTotal,
		s.bulkRequestTotal,
		s.batchFlushTotal,
		s.bulkRetryTotal,
		s.sqlStatementTotal,
		s.rowsAffectedTotal,
		s.execErrorTotal,
		s.fallbackIsolationTotal,
		s.eventSkippedTotal,
		s.pipelineSlotWaitTotal,
		s.pipelineKeyConflictWaitTotal,
		s.actionTotal,
	} {
		if d != nil {
			ch <- d
		}
	}
}

func emitConstMetric(
	ch chan<- prometheus.Metric,
	desc *prometheus.Desc,
	valueType prometheus.ValueType,
	val float64,
	labels ...string,
) {
	if desc == nil {
		return
	}
	if valueType == prometheus.CounterValue && (val < 0 || math.IsNaN(val) || math.IsInf(val, 0)) {
		logger.Log.Warn("skipping invalid prometheus counter metric", "desc", desc.String(), "value", val)
		return
	}
	m, err := prometheus.NewConstMetric(desc, valueType, val, labels...)
	if err != nil {
		logger.Log.Warn("failed to create prometheus metric", "error", err)
		return
	}
	ch <- m
}

func emitConstHistogram(ch chan<- prometheus.Metric, desc *prometheus.Desc, snap bulk.HistogramSnapshot) {
	if desc == nil {
		return
	}
	if math.IsNaN(snap.Sum) || math.IsInf(snap.Sum, 0) || snap.Sum < 0 {
		logger.Log.Warn("skipping invalid prometheus histogram sum", "desc", desc.String(), "sum", snap.Sum)
		return
	}
	m, err := prometheus.NewConstHistogram(desc, snap.Count, snap.Sum, snap.Buckets)
	if err != nil {
		logger.Log.Warn("failed to create prometheus histogram", "error", err)
		return
	}
	ch <- m
}

func (s *Collector) Collect(ch chan<- prometheus.Metric) {
	if s == nil || s.bulk == nil {
		return
	}
	snap := s.bulk.SnapshotMetrics()
	s.collectLatencyAndGauges(ch, &snap)
	s.collectCounters(ch, &snap)
}

func (s *Collector) collectLatencyAndGauges(ch chan<- prometheus.Metric, snap *bulk.MetricSnapshot) {
	emitConstMetric(ch, s.processLatency, prometheus.GaugeValue, float64(snap.ProcessLatencyMs))
	emitConstHistogram(ch, s.processLatencySeconds, snap.ProcessLatencyHistogram)
	emitConstMetric(ch, s.bulkRequestProcessLatency, prometheus.GaugeValue, float64(snap.BulkRequestProcessLatencyMs))
	emitConstHistogram(ch, s.bulkRequestDurationSeconds, snap.BulkRequestDurationHistogram)
	emitConstHistogram(ch, s.mapperDurationSeconds, snap.MapperDurationHistogram)

	emitConstMetric(ch, s.batchSize, prometheus.GaugeValue, float64(snap.BatchSize))
	emitConstMetric(ch, s.batchByteSize, prometheus.GaugeValue, float64(snap.BatchByteSize))
	emitConstMetric(ch, s.batchInFlight, prometheus.GaugeValue, float64(snap.BatchInFlight))
	emitConstMetric(ch, s.pipelinePendingAcks, prometheus.GaugeValue, float64(snap.PipelinePendingAcks))
	emitConstMetric(ch, s.lastFlushTimestampSeconds, prometheus.GaugeValue, snap.LastFlushTimestampSec)

	emitConstMetric(ch, s.dbOpenConnections, prometheus.GaugeValue, float64(snap.DBPool.OpenConnections))
	emitConstMetric(ch, s.dbInUseConnections, prometheus.GaugeValue, float64(snap.DBPool.InUse))
	emitConstMetric(ch, s.dbIdleConnections, prometheus.GaugeValue, float64(snap.DBPool.Idle))
	emitConstMetric(ch, s.dbWaitCountTotal, prometheus.CounterValue, float64(snap.DBPool.WaitCount))
	emitConstMetric(ch, s.dbWaitDurationSecondsTotal, prometheus.CounterValue, snap.DBPool.WaitDurationSec)
}

func (s *Collector) collectCounters(ch chan<- prometheus.Metric, snap *bulk.MetricSnapshot) {
	emitConstMetric(ch, s.bulkRequestTotal, prometheus.CounterValue, float64(snap.BulkRequestSuccessTotal), "success")
	emitConstMetric(ch, s.bulkRequestTotal, prometheus.CounterValue, float64(snap.BulkRequestErrorTotal), "error")

	emitConstMetric(ch, s.batchFlushTotal, prometheus.CounterValue, float64(snap.BatchFlushSizeTotal), "size")
	emitConstMetric(ch, s.batchFlushTotal, prometheus.CounterValue, float64(snap.BatchFlushBytesTotal), "bytes")
	emitConstMetric(ch, s.batchFlushTotal, prometheus.CounterValue, float64(snap.BatchFlushBatchEndTotal), "batch_end")
	emitConstMetric(ch, s.batchFlushTotal, prometheus.CounterValue, float64(snap.BatchFlushTickerTotal), "ticker")
	emitConstMetric(ch, s.batchFlushTotal, prometheus.CounterValue, float64(snap.BatchFlushShutdownTotal), "shutdown")

	emitConstMetric(ch, s.bulkRetryTotal, prometheus.CounterValue, float64(snap.RetryDeadlockTotal), "deadlock")
	emitConstMetric(ch, s.bulkRetryTotal, prometheus.CounterValue, float64(snap.RetrySerializationTotal), "serialization")
	emitConstMetric(ch, s.bulkRetryTotal, prometheus.CounterValue, float64(snap.RetryLockTimeoutTotal), "lock_timeout")
	emitConstMetric(ch, s.bulkRetryTotal, prometheus.CounterValue, float64(snap.RetryConnectionTotal), "connection")
	emitConstMetric(ch, s.bulkRetryTotal, prometheus.CounterValue, float64(snap.RetryTimeoutTotal), "timeout")

	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtInsertTotal), "insert")
	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtUpsertTotal), "upsert")
	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtUpdateTotal), "update")
	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtDeleteTotal), "delete")
	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtRawTotal), "raw")
	emitConstMetric(ch, s.sqlStatementTotal, prometheus.CounterValue, float64(snap.StmtCustomTotal), "custom")
	emitConstMetric(ch, s.rowsAffectedTotal, prometheus.CounterValue, float64(snap.RowsAffectedTotal))

	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorDeadlockTotal), "deadlock")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorSerializationTotal), "serialization")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorLockTimeoutTotal), "lock_timeout")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorConnectionTotal), "connection")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorConstraintTotal), "constraint")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorTimeoutTotal), "timeout")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorCanceledTotal), "canceled")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorSyntaxTotal), "syntax")
	emitConstMetric(ch, s.execErrorTotal, prometheus.CounterValue, float64(snap.ErrorOtherTotal), "other")
	emitConstMetric(ch, s.fallbackIsolationTotal, prometheus.CounterValue, float64(snap.FallbackIsolationTotal))

	emitConstMetric(ch, s.eventSkippedTotal, prometheus.CounterValue, float64(snap.EventSkippedTotal))
	emitConstMetric(ch, s.pipelineSlotWaitTotal, prometheus.CounterValue, float64(snap.PipelineSlotWaitTotal))
	emitConstMetric(ch, s.pipelineKeyConflictWaitTotal, prometheus.CounterValue, float64(snap.PipelineKeyConflictWaitTotal))

	for _, act := range snap.Actions {
		emitConstMetric(ch, s.actionTotal, prometheus.CounterValue, float64(act.Count), act.Result, act.Kind, act.Table)
	}
}

func newDesc(subsystem, name, help string, labels ...string) *prometheus.Desc {
	if labels == nil {
		labels = []string{}
	}
	return prometheus.NewDesc(prometheus.BuildFQName(helpers.Name, subsystem, name), help, labels, nil)
}

// NewMetricCollector builds a Prometheus collector for bulk.
func NewMetricCollector(b *bulk.Bulk) *Collector {
	c := &Collector{bulk: b}
	c.initLatencyAndGaugeDescs()
	c.initCounterDescs()
	return c
}

func (s *Collector) initLatencyAndGaugeDescs() {
	s.processLatency = newDesc(
		"sql_connector_latency_ms",
		"current",
		"Latest end-to-end connector latency from Couchbase event time to SQL batch flush completion in milliseconds.",
	)
	s.processLatencySeconds = newDesc(
		"sql_connector_latency",
		"seconds",
		"Histogram of end-to-end connector latency from Couchbase event time to SQL batch flush completion in seconds.",
	)
	s.bulkRequestProcessLatency = newDesc(
		"sql_connector_bulk_request_process_latency_ms",
		"current",
		"Duration of the latest SQL bulk batch flush in milliseconds.",
	)
	s.bulkRequestDurationSeconds = newDesc(
		"sql_connector_bulk_request_duration",
		"seconds",
		"Histogram of SQL bulk batch flush duration in seconds.",
	)
	s.mapperDurationSeconds = newDesc(
		"sql_connector_mapper_duration",
		"seconds",
		"Histogram of time spent mapping DCP micro-batches into SQL models in seconds.",
	)
	s.batchSize = newDesc(
		"sql_connector_batch_size",
		"current",
		"Number of SQL actions sent in the latest bulk batch flush.",
	)
	s.batchByteSize = newDesc(
		"sql_connector_batch_byte_size",
		"current",
		"Estimated byte size of SQL actions sent in the latest bulk batch flush.",
	)
	s.batchInFlight = newDesc(
		"sql_connector_batch_in_flight",
		"current",
		"Current number of SQL bulk batch flushes in flight.",
	)
	s.pipelinePendingAcks = newDesc(
		"sql_connector_pipeline_pending_acks",
		"current",
		"Current FIFO offset acknowledgment queue depth in the concurrent bulk pipeline.",
	)
	s.lastFlushTimestampSeconds = newDesc(
		"sql_connector_last_flush_timestamp",
		"seconds",
		"Unix timestamp in seconds of the most recent successful SQL bulk flush (0 before first success).",
	)
	s.dbOpenConnections = newDesc(
		"sql_connector_db_open_connections",
		"current",
		"Current number of established connections (in-use plus idle) in the database/sql pool.",
	)
	s.dbInUseConnections = newDesc(
		"sql_connector_db_in_use_connections",
		"current",
		"Current number of connections actively in use in the database/sql pool.",
	)
	s.dbIdleConnections = newDesc(
		"sql_connector_db_idle_connections",
		"current",
		"Current number of idle connections in the database/sql pool.",
	)
	s.dbWaitCountTotal = newDesc(
		"sql_connector_db_wait_count",
		"total",
		"Total number of connections waited for in the database/sql pool.",
	)
	s.dbWaitDurationSecondsTotal = newDesc(
		"sql_connector_db_wait_duration_seconds",
		"total",
		"Total time blocked waiting for a new connection in the database/sql pool in seconds.",
	)
}

func (s *Collector) initCounterDescs() {
	s.bulkRequestTotal = newDesc(
		"sql_connector_bulk_request",
		"total",
		"Total SQL bulk batch requests completed by outcome.",
		"result",
	)
	s.batchFlushTotal = newDesc(
		"sql_connector_batch_flush",
		"total",
		"Total SQL batches flushed by trigger reason.",
		"reason",
	)
	s.bulkRetryTotal = newDesc(
		"sql_connector_bulk_retry",
		"total",
		"Total transient SQL bulk batch retries triggered by error reason.",
		"reason",
	)
	s.sqlStatementTotal = newDesc(
		"sql_connector_sql_statement",
		"total",
		"Total executed SQL statements (post-coalescing) by statement kind.",
		"kind",
	)
	s.rowsAffectedTotal = newDesc(
		"sql_connector_rows_affected",
		"total",
		"Total SQL rows reported affected across executed statements.",
	)
	s.execErrorTotal = newDesc(
		"sql_connector_exec_error",
		"total",
		"Total failed SQL bulk executions classified by error reason.",
		"reason",
	)
	s.fallbackIsolationTotal = newDesc(
		"sql_connector_fallback_isolation",
		"total",
		"Total times a failed multi-row batch fell back to per-action execution for SinkResponseHandler isolation.",
	)
	s.eventSkippedTotal = newDesc(
		"sql_connector_event_skipped",
		"total",
		"Total DCP events discarded by the mapper or with an unknown event kind.",
	)
	s.pipelineSlotWaitTotal = newDesc(
		"sql_connector_pipeline_slot_wait",
		"total",
		"Total times the concurrent pipeline waited for a free in-flight flush slot.",
	)
	s.pipelineKeyConflictWaitTotal = newDesc(
		"sql_connector_pipeline_key_conflict_wait",
		"total",
		"Total times the concurrent pipeline waited on an in-flight ordering key conflict.",
	)
	s.actionTotal = newDesc(
		"sql_connector_action",
		"total",
		"Total SQL actions processed by outcome, model kind, and target table.",
		"result", "kind", "table",
	)
}
