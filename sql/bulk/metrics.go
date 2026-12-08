package bulk

import (
	"math"
	"sort"
	"sync/atomic"
	"time"
)

const (
	overflowTableLabel      = "__other__"
	maxTrackedActionLabels  = 1000
	latencyHistogramBuckets = 14
)

type flushReason uint8

const (
	flushReasonSize flushReason = iota
	flushReasonBytes
	flushReasonBatchEnd
	flushReasonTicker
	flushReasonShutdown
)

var (
	latencyBucketBoundsSec = [latencyHistogramBuckets]float64{
		0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0,
	}

	latencyBucketBoundsNs = [latencyHistogramBuckets]int64{
		int64(1 * time.Millisecond),
		int64(5 * time.Millisecond),
		int64(10 * time.Millisecond),
		int64(25 * time.Millisecond),
		int64(50 * time.Millisecond),
		int64(100 * time.Millisecond),
		int64(250 * time.Millisecond),
		int64(500 * time.Millisecond),
		int64(1 * time.Second),
		int64(2500 * time.Millisecond),
		int64(5 * time.Second),
		int64(10 * time.Second),
		int64(30 * time.Second),
		int64(60 * time.Second),
	}
)

// Metric holds legacy millisecond gauges for backward compatibility.
type Metric struct {
	ProcessLatencyMs            int64
	BulkRequestProcessLatencyMs int64
}

// HistogramSnapshot holds an immutable Prometheus cumulative histogram snapshot.
type HistogramSnapshot struct {
	Buckets map[float64]uint64
	Count   uint64
	Sum     float64
}

// ActionMetricKey identifies a labeled SQL action counter entry.
type actionMetricKey struct {
	result string
	kind   string
	table  string
}

// ActionMetricCount is a single snapshot entry for SQL action counters.
type ActionMetricCount struct {
	Result string
	Kind   string
	Table  string
	Count  int64
}

// DBPoolSnapshot mirrors key database/sql.DBStats pool indicators.
type DBPoolSnapshot struct {
	WaitDurationSec float64
	WaitCount       int64
	OpenConnections int
	InUse           int
	Idle            int
}

// MetricSnapshot is a thread-safe copy of all bulk processor metrics.
type MetricSnapshot struct {
	ProcessLatencyHistogram      HistogramSnapshot
	BulkRequestDurationHistogram HistogramSnapshot
	MapperDurationHistogram      HistogramSnapshot
	Actions                      []ActionMetricCount
	DBPool                       DBPoolSnapshot
	ProcessLatencyMs             int64
	BulkRequestProcessLatencyMs  int64
	BatchSize                    int64
	BatchByteSize                int64
	BatchInFlight                int64
	PipelinePendingAcks          int64
	LastFlushTimestampSec        float64
	BulkRequestSuccessTotal      uint64
	BulkRequestErrorTotal        uint64
	BatchFlushSizeTotal          uint64
	BatchFlushBytesTotal         uint64
	BatchFlushBatchEndTotal      uint64
	BatchFlushTickerTotal        uint64
	BatchFlushShutdownTotal      uint64
	RetryDeadlockTotal           uint64
	RetrySerializationTotal      uint64
	RetryLockTimeoutTotal        uint64
	RetryConnectionTotal         uint64
	RetryTimeoutTotal            uint64
	StmtInsertTotal              uint64
	StmtUpsertTotal              uint64
	StmtUpdateTotal              uint64
	StmtDeleteTotal              uint64
	StmtRawTotal                 uint64
	StmtCustomTotal              uint64
	RowsAffectedTotal            uint64
	ErrorDeadlockTotal           uint64
	ErrorSerializationTotal      uint64
	ErrorLockTimeoutTotal        uint64
	ErrorConnectionTotal         uint64
	ErrorConstraintTotal         uint64
	ErrorTimeoutTotal            uint64
	ErrorCanceledTotal           uint64
	ErrorSyntaxTotal             uint64
	ErrorOtherTotal              uint64
	FallbackIsolationTotal       uint64
	EventSkippedTotal            uint64
	PipelineSlotWaitTotal        uint64
	PipelineKeyConflictWaitTotal uint64
}

type latencyHistogram struct {
	buckets    [latencyHistogramBuckets + 1]atomic.Uint64
	sumSecBits atomic.Uint64
}

func atomicAddFloat64(bits *atomic.Uint64, delta float64) {
	if delta == 0 {
		return
	}
	for {
		oldBits := bits.Load()
		newBits := math.Float64bits(math.Float64frombits(oldBits) + delta)
		if bits.CompareAndSwap(oldBits, newBits) {
			return
		}
	}
}

func (h *latencyHistogram) observe(d time.Duration) {
	ns := max(d.Nanoseconds(), 0)
	idx := latencyHistogramBuckets
	for i := range latencyHistogramBuckets {
		if ns <= latencyBucketBoundsNs[i] {
			idx = i
			break
		}
	}
	h.buckets[idx].Add(1)
	atomicAddFloat64(&h.sumSecBits, float64(ns)/float64(time.Second))
}

func (h *latencyHistogram) snapshot() HistogramSnapshot {
	sum := math.Float64frombits(h.sumSecBits.Load())
	buckets := make(map[float64]uint64, latencyHistogramBuckets)
	var cum uint64
	for i := range latencyHistogramBuckets {
		cum += h.buckets[i].Load()
		buckets[latencyBucketBoundsSec[i]] = cum
	}
	total := cum + h.buckets[latencyHistogramBuckets].Load()
	return HistogramSnapshot{
		Buckets: buckets,
		Count:   total,
		Sum:     sum,
	}
}

func (b *Bulk) recordFlushReason(reason flushReason) {
	switch reason {
	case flushReasonSize:
		b.batchFlushSizeTotal.Add(1)
	case flushReasonBytes:
		b.batchFlushBytesTotal.Add(1)
	case flushReasonBatchEnd:
		b.batchFlushBatchEndTotal.Add(1)
	case flushReasonTicker:
		b.batchFlushTickerTotal.Add(1)
	case flushReasonShutdown:
		b.batchFlushShutdownTotal.Add(1)
	}
}

func (b *Bulk) recordStatementKind(kind string) {
	switch kind {
	case actionKindInsert:
		b.stmtInsertTotal.Add(1)
	case actionKindUpsert:
		b.stmtUpsertTotal.Add(1)
	case actionKindUpdate:
		b.stmtUpdateTotal.Add(1)
	case actionKindDelete:
		b.stmtDeleteTotal.Add(1)
	case actionKindRaw:
		b.stmtRawTotal.Add(1)
	default:
		b.stmtCustomTotal.Add(1)
	}
}

func (b *Bulk) recordRetryReason(reason string) {
	switch reason {
	case errReasonDeadlock:
		b.retryDeadlockTotal.Add(1)
	case errReasonSerialization:
		b.retrySerializationTotal.Add(1)
	case errReasonLockTimeout:
		b.retryLockTimeoutTotal.Add(1)
	case errReasonTimeout:
		b.retryTimeoutTotal.Add(1)
	default:
		b.retryConnectionTotal.Add(1)
	}
}

func (b *Bulk) recordExecErrorReason(reason string) {
	switch reason {
	case errReasonDeadlock:
		b.errDeadlockTotal.Add(1)
	case errReasonSerialization:
		b.errSerializationTotal.Add(1)
	case errReasonLockTimeout:
		b.errLockTimeoutTotal.Add(1)
	case errReasonConnection:
		b.errConnectionTotal.Add(1)
	case errReasonConstraint:
		b.errConstraintTotal.Add(1)
	case errReasonTimeout:
		b.errTimeoutTotal.Add(1)
	case errReasonCanceled:
		b.errCanceledTotal.Add(1)
	case errReasonSyntax:
		b.errSyntaxTotal.Add(1)
	default:
		b.errOtherTotal.Add(1)
	}
}

func (b *Bulk) recordActionCount(result, kind, table string) {
	b.metricMu.Lock()
	if b.actionCounters == nil {
		b.actionCounters = make(map[actionMetricKey]int64)
	}
	key := actionMetricKey{result: result, kind: kind, table: table}
	if _, exists := b.actionCounters[key]; !exists && len(b.actionCounters) >= maxTrackedActionLabels {
		key.table = overflowTableLabel
	}
	b.actionCounters[key]++
	b.metricMu.Unlock()
}

func (b *Bulk) recordStmtActions(stmts []compiledStmt, result string) {
	if len(stmts) == 0 {
		return
	}
	b.metricMu.Lock()
	if b.actionCounters == nil {
		b.actionCounters = make(map[actionMetricKey]int64)
	}
	for i := range stmts {
		key := actionMetricKey{result: result, kind: stmts[i].kind, table: stmts[i].table}
		if _, exists := b.actionCounters[key]; !exists && len(b.actionCounters) >= maxTrackedActionLabels {
			key.table = overflowTableLabel
		}
		b.actionCounters[key] += int64(len(stmts[i].sourceItems))
	}
	b.metricMu.Unlock()
}

func (b *Bulk) recordBulkRequestMetrics(duration time.Duration, actionCount int, byteSize int64, err error) {
	dur := max(duration, 0)
	b.bulkDurationHist.observe(dur)
	if err != nil {
		b.bulkRequestErrorTotal.Add(1)
		reason, _ := classifySQLError(err)
		b.recordExecErrorReason(reason)
	} else {
		b.bulkRequestSuccessTotal.Add(1)
		b.lastFlushTimeUnixNano.Store(time.Now().UnixNano())
	}

	b.metricMu.Lock()
	if b.metric == nil {
		b.metric = &Metric{}
	}
	b.metric.BulkRequestProcessLatencyMs = dur.Milliseconds()
	b.lastBatchSize = int64(actionCount)
	b.lastBatchByteSize = byteSize
	b.metricMu.Unlock()
}

func (b *Bulk) recordProcessLatency(eventTime time.Time) {
	if eventTime.IsZero() {
		return
	}
	dur := max(time.Since(eventTime), 0)
	b.processLatencyHist.observe(dur)
	b.metricMu.Lock()
	if b.metric == nil {
		b.metric = &Metric{}
	}
	b.metric.ProcessLatencyMs = dur.Milliseconds()
	b.metricMu.Unlock()
}

// RecordSkippedEvents increments the counter for DCP events discarded by the mapper.
func (b *Bulk) RecordSkippedEvents(skipped uint64) {
	if b == nil || skipped == 0 {
		return
	}
	b.eventSkippedTotal.Add(skipped)
}

// RecordMapperDuration observes micro-batch mapping execution time.
func (b *Bulk) RecordMapperDuration(d time.Duration) {
	if b == nil {
		return
	}
	b.mapperDurationHist.observe(d)
}

// GetMetric returns a thread-safe copy of the legacy Metric gauges.
func (b *Bulk) GetMetric() *Metric {
	if b == nil {
		return &Metric{}
	}
	b.metricMu.Lock()
	defer b.metricMu.Unlock()
	if b.metric == nil {
		return &Metric{}
	}
	cp := *b.metric
	return &cp
}

// SnapshotMetrics copies all bulk processor metrics without holding locks across channel sends.
func (b *Bulk) SnapshotMetrics() MetricSnapshot {
	var snap MetricSnapshot
	if b == nil {
		return snap
	}

	b.metricMu.Lock()
	if b.metric != nil {
		snap.ProcessLatencyMs = b.metric.ProcessLatencyMs
		snap.BulkRequestProcessLatencyMs = b.metric.BulkRequestProcessLatencyMs
	}
	snap.BatchSize = b.lastBatchSize
	snap.BatchByteSize = b.lastBatchByteSize

	var actions []ActionMetricCount
	if len(b.actionCounters) > 0 {
		actions = make([]ActionMetricCount, 0, len(b.actionCounters))
		for k, cnt := range b.actionCounters {
			actions = append(actions, ActionMetricCount{
				Result: k.result,
				Kind:   k.kind,
				Table:  k.table,
				Count:  cnt,
			})
		}
	}
	b.metricMu.Unlock()

	if len(actions) > 1 {
		sort.Slice(actions, func(i, j int) bool {
			if actions[i].Result != actions[j].Result {
				return actions[i].Result < actions[j].Result
			}
			if actions[i].Kind != actions[j].Kind {
				return actions[i].Kind < actions[j].Kind
			}
			return actions[i].Table < actions[j].Table
		})
	}
	snap.Actions = actions
	b.snapshotAtomicCounters(&snap)
	if b.pipeline != nil {
		snap.PipelinePendingAcks = int64(b.pipeline.pendingCount())
		snap.PipelineSlotWaitTotal = b.pipeline.slotWaitTotal.Load()
		snap.PipelineKeyConflictWaitTotal = b.pipeline.keyConflictWaitTotal.Load()
	}
	if b.sqlClient != nil {
		st := b.sqlClient.Stats()
		snap.DBPool = DBPoolSnapshot{
			OpenConnections: st.OpenConnections,
			InUse:           st.InUse,
			Idle:            st.Idle,
			WaitCount:       st.WaitCount,
			WaitDurationSec: st.WaitDuration.Seconds(),
		}
	}
	snap.ProcessLatencyHistogram = b.processLatencyHist.snapshot()
	snap.BulkRequestDurationHistogram = b.bulkDurationHist.snapshot()
	snap.MapperDurationHistogram = b.mapperDurationHist.snapshot()
	return snap
}

func (b *Bulk) snapshotAtomicCounters(snap *MetricSnapshot) {
	snap.BatchInFlight = b.batchInFlight.Load()
	snap.BulkRequestSuccessTotal = b.bulkRequestSuccessTotal.Load()
	snap.BulkRequestErrorTotal = b.bulkRequestErrorTotal.Load()
	snap.BatchFlushSizeTotal = b.batchFlushSizeTotal.Load()
	snap.BatchFlushBytesTotal = b.batchFlushBytesTotal.Load()
	snap.BatchFlushBatchEndTotal = b.batchFlushBatchEndTotal.Load()
	snap.BatchFlushTickerTotal = b.batchFlushTickerTotal.Load()
	snap.BatchFlushShutdownTotal = b.batchFlushShutdownTotal.Load()
	snap.RetryDeadlockTotal = b.retryDeadlockTotal.Load()
	snap.RetrySerializationTotal = b.retrySerializationTotal.Load()
	snap.RetryLockTimeoutTotal = b.retryLockTimeoutTotal.Load()
	snap.RetryConnectionTotal = b.retryConnectionTotal.Load()
	snap.RetryTimeoutTotal = b.retryTimeoutTotal.Load()
	snap.StmtInsertTotal = b.stmtInsertTotal.Load()
	snap.StmtUpsertTotal = b.stmtUpsertTotal.Load()
	snap.StmtUpdateTotal = b.stmtUpdateTotal.Load()
	snap.StmtDeleteTotal = b.stmtDeleteTotal.Load()
	snap.StmtRawTotal = b.stmtRawTotal.Load()
	snap.StmtCustomTotal = b.stmtCustomTotal.Load()
	snap.RowsAffectedTotal = b.rowsAffectedTotal.Load()
	snap.ErrorDeadlockTotal = b.errDeadlockTotal.Load()
	snap.ErrorSerializationTotal = b.errSerializationTotal.Load()
	snap.ErrorLockTimeoutTotal = b.errLockTimeoutTotal.Load()
	snap.ErrorConnectionTotal = b.errConnectionTotal.Load()
	snap.ErrorConstraintTotal = b.errConstraintTotal.Load()
	snap.ErrorTimeoutTotal = b.errTimeoutTotal.Load()
	snap.ErrorCanceledTotal = b.errCanceledTotal.Load()
	snap.ErrorSyntaxTotal = b.errSyntaxTotal.Load()
	snap.ErrorOtherTotal = b.errOtherTotal.Load()
	snap.FallbackIsolationTotal = b.fallbackIsolationTotal.Load()
	snap.EventSkippedTotal = b.eventSkippedTotal.Load()
	if lastNs := b.lastFlushTimeUnixNano.Load(); lastNs > 0 {
		snap.LastFlushTimestampSec = float64(lastNs) / float64(time.Second)
	}
}
