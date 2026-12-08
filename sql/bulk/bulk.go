package bulk

import (
	"context"
	rawSql "database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Trendyol/go-dcp-sql/config"
	dcpSQL "github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp-sql/sql/client"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	"github.com/Trendyol/go-dcp/logger"
	"github.com/Trendyol/go-dcp/models"
)

const defaultShutdownDrainTimeout = 15 * time.Second

// Options supplies optional overrides when constructing a Bulk processor.
type Options struct {
	DB                  *rawSql.DB
	SinkResponseHandler dcpSQL.SinkResponseHandler
}

// Bulk manages SQL batching, multi-row coalescing, concurrent pipelined execution,
// optional transient error retries, deferred manual offset acks, and checkpoint commits.
type Bulk struct {
	latestEventTime         time.Time
	sqlClient               *rawSql.DB
	sinkResponseHandler     dcpSQL.SinkResponseHandler
	dcpCheckpointCommit     func()
	batchTicker             *time.Ticker
	commitTicker            *time.Ticker
	metric                  *Metric
	pipeline                *bulkPipeline
	stopCh                  chan struct{}
	reqCtx                  context.Context
	reqCancel               context.CancelFunc
	actionCounters          map[actionMetricKey]int64
	buffer                  []actionItem
	pendingAcks             []func()
	dialect                 dcpSQL.Dialect
	retry                   config.Retry
	processLatencyHist      latencyHistogram
	bulkDurationHist        latencyHistogram
	mapperDurationHist      latencyHistogram
	currentBufferBytes      int64
	lastBatchSize           int64
	lastBatchByteSize       int64
	batchByteSizeLimit      int64
	batchTickerDuration     time.Duration
	commitTickerDuration    time.Duration
	queryTimeout            time.Duration
	shutdownDrainTimeout    time.Duration
	batchSizeLimit          int
	concurrentRequest       int
	maxParamsPerQuery       int
	batchInFlight           atomic.Int64
	lastFlushTimeUnixNano   atomic.Int64
	bulkRequestSuccessTotal atomic.Uint64
	bulkRequestErrorTotal   atomic.Uint64
	batchFlushSizeTotal     atomic.Uint64
	batchFlushBytesTotal    atomic.Uint64
	batchFlushBatchEndTotal atomic.Uint64
	batchFlushTickerTotal   atomic.Uint64
	batchFlushShutdownTotal atomic.Uint64
	retryDeadlockTotal      atomic.Uint64
	retrySerializationTotal atomic.Uint64
	retryLockTimeoutTotal   atomic.Uint64
	retryConnectionTotal    atomic.Uint64
	retryTimeoutTotal       atomic.Uint64
	stmtInsertTotal         atomic.Uint64
	stmtUpsertTotal         atomic.Uint64
	stmtUpdateTotal         atomic.Uint64
	stmtDeleteTotal         atomic.Uint64
	stmtRawTotal            atomic.Uint64
	stmtCustomTotal         atomic.Uint64
	rowsAffectedTotal       atomic.Uint64
	errDeadlockTotal        atomic.Uint64
	errSerializationTotal   atomic.Uint64
	errLockTimeoutTotal     atomic.Uint64
	errConnectionTotal      atomic.Uint64
	errConstraintTotal      atomic.Uint64
	errTimeoutTotal         atomic.Uint64
	errCanceledTotal        atomic.Uint64
	errSyntaxTotal          atomic.Uint64
	errOtherTotal           atomic.Uint64
	fallbackIsolationTotal  atomic.Uint64
	eventSkippedTotal       atomic.Uint64
	flushLock               sync.Mutex
	commitMu                sync.Mutex
	loopMu                  sync.Mutex
	loopsWG                 sync.WaitGroup
	metricMu                sync.Mutex
	syncFatalMu             sync.Mutex
	syncFatal               any
	closeOnce               sync.Once
	dbCloseOnce             sync.Once
	dbCloseErr              error
	hasUncommittedAcks      atomic.Bool
	commitLoopRunning       atomic.Bool
	batchLoopRunning        atomic.Bool
	forceCommit             atomic.Bool
	stopping                atomic.Bool
	shuttingDown            atomic.Bool
	explicitClose           atomic.Bool
	syncCanceled            atomic.Bool
	closing                 atomic.Bool
	ownsDB                  bool
	useTransactions         bool
	skipRowsAffected        bool
	finiteMode              bool
	isDcpRebalancing        bool
}

// NewBulk creates a Bulk processor opening a new database/sql pool from cfg.
func NewBulk(cfg *config.Connector, dcpCheckpointCommit func()) (*Bulk, error) {
	return NewBulkWithOptions(cfg, dcpCheckpointCommit, Options{})
}

// NewBulkWithOptions creates a Bulk processor with optional injected *sql.DB and SinkResponseHandler.
func NewBulkWithOptions(cfg *config.Connector, dcpCheckpointCommit func(), opts Options) (*Bulk, error) {
	if cfg == nil {
		return nil, errors.New("bulk: config cannot be nil")
	}
	cloned := cfg.Clone()
	cloned.ApplyDefaults()
	if opts.DB == nil {
		if err := cloned.Validate(); err != nil {
			return nil, fmt.Errorf("bulk: %w", err)
		}
	} else {
		if err := cloned.SQL.ValidateRuntime(); err != nil {
			return nil, fmt.Errorf("bulk: %w", err)
		}
	}
	byteLimit, err := config.ParseBatchByteSizeLimit(cloned.SQL.BatchByteSizeLimit)
	if err != nil {
		return nil, fmt.Errorf("bulk: %w", err)
	}

	db := opts.DB
	ownsDB := false
	if db == nil {
		db, err = client.NewSQLClient(cloned.SQL)
		if err != nil {
			return nil, err
		}
		ownsDB = true
	}

	succeeded := false
	defer func() {
		if !succeeded && ownsDB && db != nil {
			_ = db.Close()
		}
	}()

	if cloned.SQL.PingOnStartEnabled() {
		if err := client.Ping(context.Background(), db, cloned.SQL.ConnectTimeout); err != nil {
			return nil, err
		}
	}

	if opts.SinkResponseHandler != nil {
		opts.SinkResponseHandler.OnInit(&dcpSQL.SinkResponseHandlerInitContext{
			DB:     db,
			Config: cloned.SQL.Clone(),
		})
	}

	var commitTickerDur time.Duration
	if cloned.SQL.BatchCommitTickerDuration != nil {
		commitTickerDur = *cloned.SQL.BatchCommitTickerDuration
	}
	dialect := dcpSQL.Dialect(cloned.SQL.EffectiveDialect())
	maxParams := cloned.SQL.MaxParamsPerQuery
	if maxParams <= 0 {
		maxParams = dialect.DefaultMaxParams()
	}

	reqCtx, reqCancel := context.WithCancel(context.Background())
	conc := max(cloned.SQL.ConcurrentRequest, 1)
	b := &Bulk{
		sqlClient:            db,
		ownsDB:               ownsDB,
		sinkResponseHandler:  opts.SinkResponseHandler,
		dcpCheckpointCommit:  dcpCheckpointCommit,
		dialect:              dialect,
		retry:                cloned.SQL.Retry,
		useTransactions:      cloned.SQL.TransactionsEnabled(),
		skipRowsAffected:     cloned.SQL.SkipRowsAffected,
		finiteMode:           cloned.Dcp.Dcp.Mode == dcpConfig.DcpModeFinite,
		batchSizeLimit:       cloned.SQL.BatchSizeLimit,
		batchByteSizeLimit:   byteLimit,
		concurrentRequest:    conc,
		maxParamsPerQuery:    maxParams,
		batchTickerDuration:  cloned.SQL.BatchTickerDuration,
		commitTickerDuration: commitTickerDur,
		queryTimeout:         cloned.SQL.QueryTimeout,
		shutdownDrainTimeout: defaultShutdownDrainTimeout,
		stopCh:               make(chan struct{}),
		reqCtx:               reqCtx,
		reqCancel:            reqCancel,
		metric:               &Metric{},
		actionCounters:       make(map[actionMetricKey]int64),
		buffer:               make([]actionItem, 0, min(max(cloned.SQL.BatchSizeLimit, 16), 2048)),
	}
	if conc > 1 {
		b.pipeline = newBulkPipeline(conc, b.batchSizeLimit)
	}
	succeeded = true
	return b, nil
}

// DB returns the underlying database/sql pool managed by this Bulk processor.
func (b *Bulk) DB() *rawSql.DB {
	if b == nil {
		return nil
	}
	return b.sqlClient
}

func (b *Bulk) requestContext() context.Context {
	if b.reqCtx != nil {
		return b.reqCtx
	}
	return context.Background()
}

func (b *Bulk) isClosed() bool {
	if b.closing.Load() {
		return true
	}
	if b.stopCh != nil {
		select {
		case <-b.stopCh:
			return true
		default:
		}
	}
	return false
}

// IsClosed reports whether Cancel or Close has been initiated.
func (b *Bulk) IsClosed() bool {
	return b == nil || b.isClosed()
}

// SetStopping toggles graceful stream-stop mode so teardown stragglers do not panic inside go-dcp.
func (b *Bulk) SetStopping(stopping bool) {
	if b == nil {
		return
	}
	b.stopping.Store(stopping)
}

// MarkShuttingDown permanently latches shutdown mode so concurrent rebalance hooks cannot clear it.
func (b *Bulk) MarkShuttingDown() {
	if b == nil {
		return
	}
	b.shuttingDown.Store(true)
	b.stopping.Store(true)
	b.forceCommit.Store(true)
}

// MarkExplicitClose distinguishes explicit Connector.Close() from finite-mode stream completion.
func (b *Bulk) MarkExplicitClose() {
	if b == nil {
		return
	}
	b.explicitClose.Store(true)
	b.MarkShuttingDown()
}

// IsShuttingDown reports whether permanent shutdown mode has been latched.
func (b *Bulk) IsShuttingDown() bool {
	return b != nil && b.shuttingDown.Load()
}

// IsStopping reports whether the processor is in stopping or shutdown mode.
func (b *Bulk) IsStopping() bool {
	return b != nil && (b.stopping.Load() || b.shuttingDown.Load())
}

func (b *Bulk) isStopping() bool {
	return b.stopping.Load() || b.shuttingDown.Load()
}

// SetForceCommit toggles synchronous commits after each acknowledged batch.
func (b *Bulk) SetForceCommit(force bool) {
	if b == nil {
		return
	}
	b.forceCommit.Store(force)
}

func (b *Bulk) isForceCommit() bool {
	return b.forceCommit.Load() || b.shuttingDown.Load()
}

func (b *Bulk) isShutdownCancellation(err error) bool {
	if b.requestContext().Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) && (b.closing.Load() || b.shuttingDown.Load()) {
		return true
	}
	if b.closing.Load() || b.explicitClose.Load() || (b.shuttingDown.Load() && !b.finiteMode) {
		return errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, os.ErrDeadlineExceeded) ||
			errors.Is(err, net.ErrClosed)
	}
	return false
}

func (b *Bulk) isShutdownPanicVal(v any) bool {
	err, ok := v.(error)
	if !ok {
		return false
	}
	return b.isShutdownCancellation(err)
}

func (b *Bulk) recordSyncFatal(val any) {
	if val == nil {
		return
	}
	b.syncFatalMu.Lock()
	if b.syncFatal == nil {
		b.syncFatal = val
	}
	b.syncFatalMu.Unlock()
}

func (b *Bulk) peekSyncFatal() any {
	b.syncFatalMu.Lock()
	sf := b.syncFatal
	b.syncFatalMu.Unlock()
	return sf
}

func (b *Bulk) takeSyncFatal() any {
	b.syncFatalMu.Lock()
	sf := b.syncFatal
	b.syncFatal = nil
	b.syncFatalMu.Unlock()
	return sf
}

func (b *Bulk) checkSyncFatalOrHalted() bool {
	if sf := b.peekSyncFatal(); sf != nil {
		if !b.isStopping() && !b.isClosed() {
			if taken := b.takeSyncFatal(); taken != nil {
				panic(taken)
			}
			panic(sf)
		}
		return true
	}
	return b.isClosed() || b.syncCanceled.Load()
}

func (b *Bulk) isSyncHalted() bool {
	return b.isClosed() || b.syncCanceled.Load() || b.peekSyncFatal() != nil
}

func (b *Bulk) hasFatalErr() bool {
	if b == nil {
		return false
	}
	if b.peekSyncFatal() != nil {
		return true
	}
	return b.pipeline != nil && b.pipeline.hasFatal()
}

func (b *Bulk) wasCanceled() bool {
	if b.syncCanceled.Load() {
		return true
	}
	return b.pipeline != nil && b.pipeline.wasCanceled()
}

// TakeFatalErr returns and clears any latched fatal error.
func (b *Bulk) TakeFatalErr() any {
	if b == nil {
		return nil
	}
	sf := b.takeSyncFatal()
	var pf any
	if b.pipeline != nil {
		pf = b.pipeline.takeFatal()
	}
	if sf != nil {
		return sf
	}
	return pf
}

// Cancel aborts in-flight SQL executions and wakes blocked pipeline waiters.
func (b *Bulk) Cancel() {
	if b == nil {
		return
	}
	b.closing.Store(true)
	if b.reqCancel != nil {
		b.reqCancel()
	}
	if b.pipeline != nil {
		b.pipeline.wake()
	}
}

func (b *Bulk) closeStopCh() {
	if b.stopCh == nil {
		return
	}
	select {
	case <-b.stopCh:
	default:
		close(b.stopCh)
	}
}

// StartBulk starts the legacy batch flush ticker loop (safe to call idempotently).
func (b *Bulk) StartBulk() {
	if b == nil || b.batchTickerDuration <= 0 {
		return
	}
	b.loopMu.Lock()
	if b.isClosed() || b.batchLoopRunning.Load() {
		b.loopMu.Unlock()
		return
	}
	ticker := time.NewTicker(b.batchTickerDuration)
	b.batchTicker = ticker
	b.batchLoopRunning.Store(true)
	b.loopsWG.Add(1)
	stopCh := b.stopCh
	b.loopMu.Unlock()

	go func() {
		defer func() {
			ticker.Stop()
			b.batchLoopRunning.Store(false)
			b.loopsWG.Done()
		}()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				b.FlushActions()
			}
		}
	}()
}

// StartCommitLoop starts decoupled periodic checkpoint commits while uncommitted acks exist.
func (b *Bulk) StartCommitLoop() {
	if b == nil || b.commitTickerDuration <= 0 {
		return
	}
	b.loopMu.Lock()
	if b.isClosed() || b.commitLoopRunning.Load() {
		b.loopMu.Unlock()
		return
	}
	ticker := time.NewTicker(b.commitTickerDuration)
	b.commitTicker = ticker
	b.commitLoopRunning.Store(true)
	b.loopsWG.Add(1)
	stopCh := b.stopCh
	b.loopMu.Unlock()

	go func() {
		defer func() {
			ticker.Stop()
			b.commitLoopRunning.Store(false)
			b.loopsWG.Done()
		}()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				b.FlushPendingCommit()
			}
		}
	}()
}

func (b *Bulk) commitAfterAck(commitFn func()) {
	b.hasUncommittedAcks.Store(true)
	if !b.commitLoopRunning.Load() || b.isForceCommit() {
		b.runCommit(commitFn)
	}
}

// FlushPendingCommit persists acknowledged checkpoints when new acks exist and no fatal error is latched.
func (b *Bulk) FlushPendingCommit() {
	if b == nil || b.hasFatalErr() || b.wasCanceled() {
		return
	}
	if !b.hasUncommittedAcks.Load() {
		return
	}
	b.runCommit(b.dcpCheckpointCommit)
}

func (b *Bulk) runCommit(commitFn func()) {
	fn := commitFn
	if fn == nil {
		fn = b.dcpCheckpointCommit
	}
	if fn == nil {
		return
	}
	b.commitMu.Lock()
	defer b.commitMu.Unlock()
	if b.hasFatalErr() || b.wasCanceled() {
		return
	}
	if !b.hasUncommittedAcks.Swap(false) {
		return
	}
	fn()
}

// Drain waits for all in-flight pipelined batches and re-panics any latched fatal error.
func (b *Bulk) Drain() {
	if b == nil {
		return
	}
	if b.pipeline != nil {
		b.pipeline.drain(true)
	}
	if sf := b.takeSyncFatal(); sf != nil {
		panic(sf)
	}
}

// DrainErr waits for in-flight batches without panicking, keeping fatal errors latched.
func (b *Bulk) DrainErr() any {
	if b == nil {
		return nil
	}
	var pf any
	if b.pipeline != nil {
		pf = b.pipeline.drain(false)
	}
	if sf := b.peekSyncFatal(); sf != nil {
		return sf
	}
	return pf
}

// Close flushes buffered actions, drains in-flight requests within a bounded timeout,
// commits pending checkpoints, stops background loops, and closes an owned *sql.DB.
func (b *Bulk) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.MarkShuttingDown()

		drainTimeout := b.shutdownDrainTimeout
		if drainTimeout <= 0 {
			drainTimeout = defaultShutdownDrainTimeout
		}
		timer := time.AfterFunc(drainTimeout, b.Cancel)
		defer timer.Stop()

		b.loopMu.Lock()
		b.closeStopCh()
		if b.batchTicker != nil {
			b.batchTicker.Stop()
		}
		if b.commitTicker != nil {
			b.commitTicker.Stop()
		}
		b.loopMu.Unlock()
		if b.pipeline != nil {
			b.pipeline.wake()
		}

		b.flushLock.Lock()
		if len(b.buffer) > 0 && !b.isDcpRebalancing && !b.syncCanceled.Load() && b.peekSyncFatal() == nil {
			b.recordFlushReason(flushReasonShutdown)
			b.flushBufferLocked(true)
		}
		b.clearBufferLocked()
		b.flushLock.Unlock()

		b.DrainErr()
		b.FlushPendingCommit()
		b.loopsWG.Wait()
		b.Cancel()
	})
	_ = b.CloseDB()
}

// CloseDB closes the underlying *sql.DB if this Bulk instance opened it.
func (b *Bulk) CloseDB() error {
	if b == nil || !b.ownsDB || b.sqlClient == nil {
		return nil
	}
	b.dbCloseOnce.Do(func() {
		b.dbCloseErr = b.sqlClient.Close()
	})
	return b.dbCloseErr
}

// PrepareStartRebalancing drops unacknowledged legacy buffered actions during rebalance.
func (b *Bulk) PrepareStartRebalancing() {
	if b == nil {
		return
	}
	b.flushLock.Lock()
	defer b.flushLock.Unlock()
	b.isDcpRebalancing = true
	b.clearBufferLocked()
}

// PrepareEndRebalancing resumes accepting legacy actions after rebalance completes.
func (b *Bulk) PrepareEndRebalancing() {
	if b == nil {
		return
	}
	b.flushLock.Lock()
	defer b.flushLock.Unlock()
	b.isDcpRebalancing = false
}

func (b *Bulk) clearBufferLocked() {
	maxCap := maxRetainedSliceCap(b.batchSizeLimit)
	if cap(b.buffer) > maxCap {
		b.buffer = make([]actionItem, 0, min(max(b.batchSizeLimit, 16), 2048))
	} else {
		clear(b.buffer)
		b.buffer = b.buffer[:0]
	}
	if cap(b.pendingAcks) > maxRetainedPendingAcks {
		b.pendingAcks = nil
	} else {
		clear(b.pendingAcks)
		b.pendingAcks = b.pendingAcks[:0]
	}
	b.currentBufferBytes = 0
	b.latestEventTime = time.Time{}
}

func (b *Bulk) preAppendLimitReason(count int, currentBytes, addBytes int64) (flushReason, bool) {
	if b.batchSizeLimit > 0 && count+1 > b.batchSizeLimit {
		return flushReasonSize, true
	}
	if b.batchByteSizeLimit > 0 && currentBytes+addBytes > b.batchByteSizeLimit {
		return flushReasonBytes, true
	}
	return 0, false
}

func (b *Bulk) postAppendFlushReason(count int, totalBytes int64) (flushReason, bool) {
	if b.batchSizeLimit > 0 && count >= b.batchSizeLimit {
		return flushReasonSize, true
	}
	if b.batchByteSizeLimit > 0 && totalBytes >= b.batchByteSizeLimit {
		return flushReasonBytes, true
	}
	return 0, false
}

// AddActions appends SQL actions in legacy single-event listener mode, deferring
// ctx.Ack() strictly until after SQL execution succeeds.
func (b *Bulk) AddActions(ctx *models.ListenerContext, eventTime time.Time, actions []dcpSQL.Model) {
	if b == nil {
		return
	}
	b.flushLock.Lock()
	defer b.flushLock.Unlock()

	if b.isDcpRebalancing {
		logger.Log.Warn("could not add new action to batch while rebalancing")
		return
	}
	if b.checkSyncFatalOrHalted() {
		return
	}
	if len(actions) == 0 {
		if ctx != nil {
			if len(b.buffer) > 0 {
				b.pendingAcks = append(b.pendingAcks, ctx.Ack)
			} else {
				ctx.Ack()
				b.commitAfterAck(nil)
			}
		}
		return
	}

	lastIdx := len(actions) - 1
	for i, model := range actions {
		if model == nil {
			if i == lastIdx && ctx != nil {
				b.pendingAcks = append(b.pendingAcks, ctx.Ack)
			}
			continue
		}
		item := actionItem{
			model:       model,
			orderingKey: resolveOrderingKey(model, ""),
			estBytes:    estimateModelBytes(model),
		}
		if len(b.buffer) > 0 {
			if reason, exceed := b.preAppendLimitReason(len(b.buffer), b.currentBufferBytes, item.estBytes); exceed {
				b.recordFlushReason(reason)
				b.flushBufferLocked(false)
				if b.isSyncHalted() {
					return
				}
			}
		}
		b.buffer = append(b.buffer, item)
		b.currentBufferBytes += item.estBytes
		if !eventTime.IsZero() {
			b.latestEventTime = eventTime
		}
		if i == lastIdx && ctx != nil {
			b.pendingAcks = append(b.pendingAcks, ctx.Ack)
		}
		if reason, flush := b.postAppendFlushReason(len(b.buffer), b.currentBufferBytes); flush {
			b.recordFlushReason(reason)
			b.flushBufferLocked(false)
			if b.isSyncHalted() {
				return
			}
		}
	}
}

// FlushActions flushes any buffered legacy actions or pending checkpoint commits.
func (b *Bulk) FlushActions() {
	if b == nil {
		return
	}
	b.flushLock.Lock()
	defer b.flushLock.Unlock()
	if b.isDcpRebalancing || b.checkSyncFatalOrHalted() {
		return
	}
	if len(b.buffer) > 0 {
		b.recordFlushReason(flushReasonTicker)
		b.flushBufferLocked(false)
		return
	}
	b.FlushPendingCommit()
}

func (b *Bulk) flushBufferLocked(suppressPanic bool) {
	if len(b.buffer) == 0 {
		return
	}
	panicVal, canceled := b.executeItemsSafe(b.buffer, b.currentBufferBytes, b.latestEventTime)
	if canceled {
		b.syncCanceled.Store(true)
		b.clearBufferLocked()
		return
	}
	if panicVal != nil {
		b.recordSyncFatal(panicVal)
		b.clearBufferLocked()
		if suppressPanic || b.isStopping() || b.isClosed() {
			return
		}
		b.takeSyncFatal()
		panic(panicVal)
	}
	acks := make([]func(), len(b.pendingAcks))
	copy(acks, b.pendingAcks)
	b.clearBufferLocked()
	b.resetBatchTicker()
	for _, ack := range acks {
		if ack != nil {
			ack()
		}
	}
	if len(acks) > 0 {
		b.commitAfterAck(nil)
	}
}

func (b *Bulk) resetBatchTicker() {
	if b.batchTickerDuration <= 0 {
		return
	}
	b.loopMu.Lock()
	if b.batchTicker != nil && !b.isClosed() {
		b.batchTicker.Reset(b.batchTickerDuration)
	}
	b.loopMu.Unlock()
}

// ProcessBatch processes a micro-batch delivered by go-dcp's BatchConsumer.
// mapAt returns each item's event timestamp, fallback ordering key, and mapped SQL models.
func (b *Bulk) ProcessBatch(
	count int,
	mapAt func(i int) (time.Time, string, []dcpSQL.Model),
	ackFn func(),
	commitFn func(),
) {
	if b == nil || count <= 0 {
		return
	}
	if b.pipeline != nil {
		b.processBatchPipelined(count, mapAt, ackFn, commitFn)
		return
	}
	b.processBatchSync(count, mapAt, ackFn, commitFn)
}

func (b *Bulk) executeSyncChunk(chunk []actionItem, chunkBytes int64, latestTime time.Time) bool {
	if len(chunk) == 0 {
		return true
	}
	panicVal, canceled := b.executeItemsSafe(chunk, chunkBytes, latestTime)
	if canceled {
		b.syncCanceled.Store(true)
		return false
	}
	if panicVal != nil {
		b.recordSyncFatal(panicVal)
		if b.isStopping() || b.isClosed() {
			return false
		}
		b.takeSyncFatal()
		panic(panicVal)
	}
	return true
}

func (b *Bulk) processBatchSync(
	count int,
	mapAt func(i int) (time.Time, string, []dcpSQL.Model),
	ackFn func(),
	commitFn func(),
) {
	b.flushLock.Lock()
	defer b.flushLock.Unlock()

	if b.isDcpRebalancing {
		logger.Log.Warn("could not process batch while rebalancing")
		return
	}
	if b.checkSyncFatalOrHalted() {
		return
	}

	chunk := make([]actionItem, 0, min(max(b.batchSizeLimit, 16), count))
	var chunkBytes int64
	var latestTime time.Time

	flushChunk := func(reason flushReason) bool {
		if len(chunk) == 0 {
			return true
		}
		b.recordFlushReason(reason)
		ok := b.executeSyncChunk(chunk, chunkBytes, latestTime)
		clear(chunk)
		chunk = chunk[:0]
		chunkBytes = 0
		latestTime = time.Time{}
		return ok
	}

	for i := range count {
		evTime, fallbackKey, modelsSlice := mapAt(i)
		for _, model := range modelsSlice {
			if model == nil {
				continue
			}
			item := actionItem{
				model:       model,
				orderingKey: resolveOrderingKey(model, fallbackKey),
				estBytes:    estimateModelBytes(model),
			}
			if len(chunk) > 0 {
				if reason, exceed := b.preAppendLimitReason(len(chunk), chunkBytes, item.estBytes); exceed && !flushChunk(reason) {
					return
				}
			}
			chunk = append(chunk, item)
			chunkBytes += item.estBytes
			if !evTime.IsZero() {
				latestTime = evTime
			}
			if reason, flush := b.postAppendFlushReason(len(chunk), chunkBytes); flush && !flushChunk(reason) {
				return
			}
		}
	}

	if !flushChunk(flushReasonBatchEnd) {
		return
	}
	if ackFn != nil {
		ackFn()
	}
	if ackFn != nil || commitFn != nil {
		b.commitAfterAck(commitFn)
	}
}

func (b *Bulk) rotateFullSlot(slot *batchSlot, addBytes int64) (*batchSlot, bool, bool) {
	if len(slot.items) == 0 {
		return slot, false, true
	}
	reason, exceed := b.preAppendLimitReason(len(slot.items), slot.byteSize, addBytes)
	if !exceed {
		return slot, false, true
	}
	if !b.pipeline.submit(b, slot, nil, nil, false) {
		return nil, false, false
	}
	b.recordFlushReason(reason)
	next, ok := b.pipeline.acquireSlot(b, b.batchSizeLimit)
	return next, true, ok
}

func (b *Bulk) finalizePipelinedSlot(
	slot *batchSlot,
	submitted int,
	ackFn func(),
	commitFn func(),
	mappingActive *bool,
) {
	if len(slot.items) > 0 {
		reason := flushReasonBatchEnd
		if r, full := b.postAppendFlushReason(len(slot.items), slot.byteSize); full {
			reason = r
		}
		*mappingActive = false
		if b.pipeline.submit(b, slot, ackFn, commitFn, true) {
			b.recordFlushReason(reason)
			if b.isForceCommit() {
				b.pipeline.drain(!b.isStopping() && !b.isClosed())
			}
		}
		return
	}

	b.pipeline.recycleSlot(slot, b.batchSizeLimit)
	if submitted > 0 || ackFn != nil || commitFn != nil {
		*mappingActive = false
		if b.pipeline.submitSkipped(b, ackFn, commitFn, true) && b.isForceCommit() {
			b.pipeline.drain(!b.isStopping() && !b.isClosed())
		}
	}
}

func (b *Bulk) processBatchPipelined(
	count int,
	mapAt func(i int) (time.Time, string, []dcpSQL.Model),
	ackFn func(),
	commitFn func(),
) {
	if !b.pipeline.beginMapping(b) {
		return
	}
	mappingActive := true
	var slot *batchSlot
	defer func() {
		if slot != nil {
			b.pipeline.recycleSlot(slot, b.batchSizeLimit)
		}
		if mappingActive {
			b.pipeline.endMapping()
		}
	}()

	var ok bool
	slot, ok = b.pipeline.acquireSlot(b, b.batchSizeLimit)
	if !ok {
		return
	}

	submitted := 0
	for i := range count {
		evTime, fallbackKey, modelsSlice := mapAt(i)
		for _, model := range modelsSlice {
			if model == nil {
				continue
			}
			item := actionItem{
				model:       model,
				orderingKey: resolveOrderingKey(model, fallbackKey),
				estBytes:    estimateModelBytes(model),
			}
			cur := slot
			slot = nil
			var rotated bool
			slot, rotated, ok = b.rotateFullSlot(cur, item.estBytes)
			if !ok {
				return
			}
			if rotated {
				submitted++
			}
			slot.add(item, evTime)
		}
	}

	cur := slot
	slot = nil
	b.finalizePipelinedSlot(cur, submitted, ackFn, commitFn, &mappingActive)
}

func (b *Bulk) executeItemsSafe(items []actionItem, estBytes int64, eventTime time.Time) (panicVal any, canceled bool) {
	defer func() {
		if r := recover(); r != nil {
			if b.isShutdownPanicVal(r) {
				canceled = true
				panicVal = nil
				return
			}
			panicVal = r
		}
	}()
	return nil, b.executeItems(items, estBytes, eventTime)
}

func (b *Bulk) executeItems(items []actionItem, estBytes int64, eventTime time.Time) bool {
	reqCtx := b.requestContext()
	if reqCtx.Err() != nil {
		return true
	}
	if b.sqlClient == nil {
		panic(errors.New("bulk sql client is nil"))
	}

	stmts, err := coalesceActions(b.dialect, b.maxParamsPerQuery, items)
	if err != nil {
		if b.sinkResponseHandler != nil {
			return b.executeItemsIndividually(reqCtx, items, estBytes, eventTime)
		}
		b.recordBulkRequestMetrics(0, len(items), estBytes, err)
		b.recordUncompiledErrors(items)
		panic(fmt.Errorf("sql batch compile error: %s", config.SanitizeCredentialsInText(err.Error())))
	}
	if len(stmts) == 0 {
		return false
	}

	b.batchInFlight.Add(1)
	defer b.batchInFlight.Add(-1)

	started := time.Now()
	rowsAffected, committedStmts, execErr := b.execStatementsWithRetry(reqCtx, stmts)
	elapsed := time.Since(started)

	if execErr != nil && b.isShutdownCancellation(execErr) {
		return true
	}

	if execErr == nil {
		b.recordBulkRequestMetrics(elapsed, len(items), estBytes, nil)
		b.recordStmtActions(stmts, "success")
		if rowsAffected > 0 {
			b.rowsAffectedTotal.Add(uint64(rowsAffected))
		}
		if b.sinkResponseHandler != nil {
			b.notifyBatchSuccess(reqCtx, stmts)
		}
		b.recordProcessLatency(eventTime)
		return false
	}

	if b.sinkResponseHandler != nil {
		b.fallbackIsolationTotal.Add(1)
		if committedStmts > 0 {
			b.recordStmtActions(stmts[:committedStmts], "success")
			if rowsAffected > 0 {
				b.rowsAffectedTotal.Add(uint64(rowsAffected))
			}
			b.notifyBatchSuccess(reqCtx, stmts[:committedStmts])
			remaining := flattenSourceItems(stmts[committedStmts:])
			return b.executeItemsIndividually(reqCtx, remaining, estBytes, eventTime)
		}
		return b.executeItemsIndividually(reqCtx, items, estBytes, eventTime)
	}

	b.recordBulkRequestMetrics(elapsed, len(items), estBytes, execErr)
	if committedStmts > 0 {
		b.recordStmtActions(stmts[:committedStmts], "success")
		b.recordStmtActions(stmts[committedStmts:], "error")
	} else {
		b.recordStmtActions(stmts, "error")
	}
	safeMsg := config.SanitizeCredentialsInText(execErr.Error())
	logger.Log.Error("error while sql bulk exec", "statements", len(stmts), "actions", len(items), "error", safeMsg)
	panic(fmt.Errorf("sql bulk exec error: %s", safeMsg))
}

func flattenSourceItems(stmts []compiledStmt) []actionItem {
	total := 0
	for i := range stmts {
		total += len(stmts[i].sourceItems)
	}
	out := make([]actionItem, 0, total)
	for i := range stmts {
		out = append(out, stmts[i].sourceItems...)
	}
	return out
}

func (b *Bulk) recordUncompiledErrors(items []actionItem) {
	for _, it := range items {
		if it.model == nil {
			continue
		}
		kind, table := classifyModel(it.model)
		b.recordActionCount("error", kind, table)
	}
}

func (b *Bulk) queryContext(parent context.Context) (context.Context, context.CancelFunc) {
	if b.queryTimeout <= 0 {
		return parent, func() {}
	}
	return context.WithTimeout(parent, b.queryTimeout)
}

func (b *Bulk) execStatementsWithRetry(reqCtx context.Context, stmts []compiledStmt) (int64, int, error) {
	maxAttempts := 1
	if b.retry.Enabled && b.retry.MaxRetries > 0 {
		maxAttempts += b.retry.MaxRetries
	}
	var lastErr error
	var totalCommitted int
	var totalRows int64
	for attempt := range maxAttempts {
		if reqCtx.Err() != nil {
			return totalRows, totalCommitted, reqCtx.Err()
		}
		rows, committed, err := b.execStatementsOnce(reqCtx, stmts[totalCommitted:])
		totalRows += rows
		totalCommitted += committed
		if err == nil {
			return totalRows, totalCommitted, nil
		}
		lastErr = err
		if b.isShutdownCancellation(err) {
			return totalRows, totalCommitted, err
		}
		reason, retryable := classifySQLError(err)
		if !retryable || attempt+1 >= maxAttempts {
			return totalRows, totalCommitted, err
		}
		b.recordRetryReason(reason)
		backoff := retryBackoffDuration(attempt, b.retry.InitialInterval, b.retry.MaxInterval)
		logger.Log.Warn(
			"retrying transient sql bulk error",
			"attempt", attempt+1,
			"maxRetries", b.retry.MaxRetries,
			"reason", reason,
			"backoff", backoff,
			"error", config.SanitizeCredentialsInText(err.Error()),
		)
		if !sleepWithContext(reqCtx, backoff) {
			return totalRows, totalCommitted, reqCtx.Err()
		}
	}
	return totalRows, totalCommitted, lastErr
}

func (b *Bulk) execStatementsOnce(reqCtx context.Context, stmts []compiledStmt) (int64, int, error) {
	qCtx, cancel := b.queryContext(reqCtx)
	defer cancel()

	// Single statement outside a transaction avoids redundant BEGIN/COMMIT round-trips
	// when the database already executes each single SQL statement atomically.
	if !b.useTransactions || len(stmts) == 1 {
		var totalRows int64
		for i := range stmts {
			b.recordStatementKind(stmts[i].kind)
			res, err := b.sqlClient.ExecContext(qCtx, stmts[i].execArgs.Query, stmts[i].execArgs.Args...)
			if err != nil {
				return totalRows, i, err
			}
			totalRows += b.readRowsAffected(res)
		}
		return totalRows, len(stmts), nil
	}

	tx, err := b.sqlClient.BeginTx(qCtx, nil)
	if err != nil {
		return 0, 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var totalRows int64
	for i := range stmts {
		b.recordStatementKind(stmts[i].kind)
		res, execErr := tx.ExecContext(qCtx, stmts[i].execArgs.Query, stmts[i].execArgs.Args...)
		if execErr != nil {
			return 0, 0, execErr
		}
		totalRows += b.readRowsAffected(res)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	committed = true
	return totalRows, len(stmts), nil
}

func (b *Bulk) readRowsAffected(res rawSql.Result) int64 {
	if b.skipRowsAffected || res == nil {
		return 0
	}
	n, err := res.RowsAffected()
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func (b *Bulk) notifyBatchSuccess(ctx context.Context, stmts []compiledStmt) {
	for i := range stmts {
		ea := stmts[i].execArgs
		for _, src := range stmts[i].sourceItems {
			b.sinkResponseHandler.OnSuccess(&dcpSQL.SinkResponseHandlerContext{
				Context:      ctx,
				Model:        src.model,
				ExecArgs:     ea,
				RowsAffected: 1,
			})
		}
	}
}

// executeItemsIndividually isolates failing actions after a multi-row batch error
// so valid rows still commit and SinkResponseHandler.OnError receives only offending items.
func (b *Bulk) executeItemsIndividually(reqCtx context.Context, items []actionItem, estBytes int64, eventTime time.Time) bool {
	started := time.Now()
	var firstErr error
	var totalRows int64

	for _, it := range items {
		if reqCtx.Err() != nil {
			return true
		}
		if it.model == nil {
			continue
		}
		kind, table := classifyModel(it.model)
		ea, cErr := compileSingleModel(b.dialect, it.model)
		if cErr != nil {
			if firstErr == nil {
				firstErr = cErr
			}
			b.recordActionCount("error", kind, table)
			b.sinkResponseHandler.OnError(&dcpSQL.SinkResponseHandlerContext{
				Context: reqCtx,
				Model:   it.model,
				Err:     cErr,
			})
			continue
		}
		qCtx, cancel := b.queryContext(reqCtx)
		b.recordStatementKind(kind)
		res, execErr := b.sqlClient.ExecContext(qCtx, ea.Query, ea.Args...)
		cancel()

		if execErr != nil && b.isShutdownCancellation(execErr) {
			return true
		}
		if execErr != nil {
			if firstErr == nil {
				firstErr = execErr
			}
			b.recordActionCount("error", kind, table)
			b.sinkResponseHandler.OnError(&dcpSQL.SinkResponseHandlerContext{
				Context:  reqCtx,
				Model:    it.model,
				ExecArgs: ea,
				Err:      execErr,
			})
			if reqCtx.Err() != nil {
				return true
			}
			continue
		}
		rows := b.readRowsAffected(res)
		totalRows += rows
		b.recordActionCount("success", kind, table)
		b.sinkResponseHandler.OnSuccess(&dcpSQL.SinkResponseHandlerContext{
			Context:      reqCtx,
			Model:        it.model,
			ExecArgs:     ea,
			RowsAffected: rows,
		})
	}

	if totalRows > 0 {
		b.rowsAffectedTotal.Add(uint64(totalRows))
	}
	b.recordBulkRequestMetrics(time.Since(started), len(items), estBytes, firstErr)
	b.recordProcessLatency(eventTime)
	return false
}
