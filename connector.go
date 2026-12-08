package dcpsql

import (
	"bytes"
	rawSql "database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Trendyol/go-dcp"
	"github.com/Trendyol/go-dcp-sql/config"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	"github.com/Trendyol/go-dcp-sql/metric"
	"github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp-sql/sql/bulk"
	dcpConfig "github.com/Trendyol/go-dcp/config"
	dcpCouchbase "github.com/Trendyol/go-dcp/couchbase"
	"github.com/Trendyol/go-dcp/logger"
	md "github.com/Trendyol/go-dcp/metadata"
	"github.com/Trendyol/go-dcp/models"
	"github.com/Trendyol/go-dcp/tracing"
	"github.com/prometheus/client_golang/prometheus"
	"gopkg.in/yaml.v3"
)

const defaultConnectorShutdownDrainTimeout = 15 * time.Second

var (
	envVarPattern = regexp.MustCompile(`\$\{([^{}]+)\}`)

	defaultNoopListenerTrace tracing.ListenerTrace = (&tracing.TracerComponent{}).
					NewListenerTracerComponent(tracing.RequestSpanContext{}).
					InitializeListenerTrace("Listen", nil)
)

type shutdownHookCollector struct {
	prometheus.Collector
	onClose func()
}

func (s *shutdownHookCollector) Close() {
	if s != nil && s.onClose != nil {
		s.onClose()
	}
}

// Connector controls the lifecycle of a Couchbase DCP-to-SQL connector.
type Connector interface {
	Start()
	Close()
	GetDcpClient() dcpCouchbase.Client
	GetSQLClient() *rawSql.DB
}

type connector struct {
	dcp                  dcp.Dcp
	mapper               Mapper
	batchMapper          BatchMapper
	mappings             *mappingIndex
	config               *config.Connector
	bulk                 *bulk.Bulk
	tracerComponent      atomic.Pointer[tracing.TracerComponent]
	stateMu              sync.Mutex
	commitStopCh         chan struct{}
	commitDoneCh         chan struct{}
	shutdownDrainTimeout time.Duration
	drainTimerMu         sync.Mutex
	drainTimer           *time.Timer
	drainTimerOnce       sync.Once
	drainTimerStopped    bool
	closeOnce            sync.Once
	shuttingDown         atomic.Bool
	explicitClose        atomic.Bool
	drainTimedOut        atomic.Bool
	useDefaultMapper     bool
	started              bool
	closing              bool
}

func (c *connector) isFiniteMode() bool {
	return c != nil && c.config != nil && c.config.Dcp.Dcp.Mode == dcpConfig.DcpModeFinite
}

func (c *connector) runCommitLoopWhenReady(stopCh, doneCh chan struct{}) {
	defer close(doneCh)
	if readyCh := c.dcp.WaitUntilReady(); readyCh != nil {
		select {
		case <-readyCh:
		case <-stopCh:
			return
		}
	}
	c.stateMu.Lock()
	isClosing := c.closing
	c.stateMu.Unlock()
	if isClosing {
		return
	}
	c.bulk.StartCommitLoop()
}

func (c *connector) Start() {
	if c == nil || c.dcp == nil {
		return
	}
	c.stateMu.Lock()
	if c.started || c.closing {
		c.stateMu.Unlock()
		return
	}
	c.started = true
	stopCh := make(chan struct{})
	c.commitStopCh = stopCh
	var doneCh chan struct{}
	if c.config != nil && c.bulk != nil &&
		c.config.SQL.BatchCommitTickerDuration != nil &&
		*c.config.SQL.BatchCommitTickerDuration > 0 {
		doneCh = make(chan struct{})
		c.commitDoneCh = doneCh
	}
	c.stateMu.Unlock()

	if doneCh != nil {
		go c.runCommitLoopWhenReady(stopCh, doneCh)
	}

	c.tracerComponent.Store(tracing.NewTracerComponent())
	startReturned := false
	defer func() {
		c.stopCommitWaiter()
		var fatal any
		if c.bulk != nil {
			c.bulk.MarkShuttingDown()
			c.bulk.Close()
			fatal = c.bulk.TakeFatalErr()
		}
		if doneCh != nil {
			<-doneCh
		}
		c.stopShutdownDrainTimer()
		if startReturned && fatal != nil {
			panic(fatal)
		}
		if startReturned && c.isFiniteMode() && !c.explicitClose.Load() && c.drainTimedOut.Load() {
			panic(errors.New("finite mode shutdown drain timed out before final SQL batches completed"))
		}
	}()
	c.dcp.Start()
	startReturned = true
}

func (c *connector) armShutdownDrainTimer() {
	c.drainTimerOnce.Do(func() {
		drainTimeout := c.shutdownDrainTimeout
		if drainTimeout <= 0 {
			drainTimeout = defaultConnectorShutdownDrainTimeout
		}
		if c.isFiniteMode() && !c.explicitClose.Load() &&
			(c.shutdownDrainTimeout <= 0 || c.shutdownDrainTimeout == defaultConnectorShutdownDrainTimeout) &&
			c.config.SQL.QueryTimeout > 0 {
			drainTimeout = max(drainTimeout, c.config.SQL.QueryTimeout+5*time.Second)
		}
		timer := time.AfterFunc(drainTimeout, func() {
			c.drainTimedOut.Store(true)
			c.bulk.Cancel()
		})
		c.drainTimerMu.Lock()
		stopped := c.drainTimerStopped
		if !stopped {
			c.drainTimer = timer
		}
		c.drainTimerMu.Unlock()
		if stopped {
			timer.Stop()
		}
	})
}

func (c *connector) stopShutdownDrainTimer() {
	c.drainTimerMu.Lock()
	c.drainTimerStopped = true
	timer := c.drainTimer
	c.drainTimer = nil
	c.drainTimerMu.Unlock()
	if timer != nil {
		timer.Stop()
	}
}

func (c *connector) beginShutdown() {
	c.shuttingDown.Store(true)
	c.stopCommitWaiter()
	c.bulk.MarkShuttingDown()
	c.armShutdownDrainTimer()
}

func (c *connector) stopCommitWaiter() {
	c.stateMu.Lock()
	c.closing = true
	if c.commitStopCh != nil {
		select {
		case <-c.commitStopCh:
		default:
			close(c.commitStopCh)
		}
	}
	c.stateMu.Unlock()
}

func (c *connector) Close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		c.explicitClose.Store(true)
		if c.bulk != nil {
			c.bulk.MarkExplicitClose()
		}
		c.beginShutdown()
		defer func() {
			c.stopShutdownDrainTimer()
			c.stateMu.Lock()
			doneCh := c.commitDoneCh
			c.stateMu.Unlock()
			if doneCh != nil {
				<-doneCh
			}
		}()

		if c.dcp != nil {
			c.dcp.Close()
		}
		if c.bulk != nil {
			c.bulk.Close()
		}
	})
}

func (c *connector) GetDcpClient() dcpCouchbase.Client {
	if c == nil || c.dcp == nil {
		return nil
	}
	return c.dcp.GetClient()
}

func (c *connector) GetSQLClient() *rawSql.DB {
	if c == nil || c.bulk == nil {
		return nil
	}
	return c.bulk.DB()
}

func (c *connector) startListenerTrace() (tracing.ListenerTrace, bool) {
	tc := c.tracerComponent.Load()
	if tc == nil || tc.IsNoop() {
		return defaultNoopListenerTrace, false
	}
	ltc := tc.NewListenerTracerComponent(tracing.RequestSpanContext{})
	return ltc.InitializeListenerTrace("Listen", nil), true
}

func eventFallbackOrderingKey(item *models.BatchItem) string {
	if len(item.Key) == 0 {
		return ""
	}
	if item.ScopeName != "" {
		return item.ScopeName + "." + item.CollectionName + "\x00" + string(item.Key)
	}
	return item.CollectionName + "\x00" + string(item.Key)
}

func (c *connector) mapBatchItem(item *models.BatchItem) (time.Time, string, []sql.Model) {
	listenerTrace, shouldFinish := c.startListenerTrace()
	if shouldFinish {
		defer listenerTrace.Finish()
	}

	var e couchbase.Event
	switch item.Kind {
	case models.BatchEventMutation:
		e = couchbase.NewMutateEvent(
			listenerTrace, item.Key, item.Value, item.CollectionName, item.EventTime, item.Cas, item.VbID,
		)
	case models.BatchEventExpiration:
		e = couchbase.NewExpireEvent(
			listenerTrace, item.Key, nil, item.CollectionName, item.EventTime, item.Cas, item.VbID,
		)
	case models.BatchEventDeletion:
		e = couchbase.NewDeleteEvent(
			listenerTrace, item.Key, item.Value, item.CollectionName, item.EventTime, item.Cas, item.VbID,
		)
	default:
		logger.Log.Warn("skipping unknown DCP batch event kind", "kind", item.Kind)
		return time.Time{}, "", nil
	}
	e.ScopeName = item.ScopeName
	e.SeqNo = item.Offset.SeqNo
	e.RevNo = item.RevNo
	e.VbUuid = item.Offset.VbUUID
	if c.bulk != nil {
		e.DB = c.bulk.DB()
	}

	fallbackKey := eventFallbackOrderingKey(item)
	if c.useDefaultMapper {
		return item.EventTime, fallbackKey, c.mappings.mapEvent(e)
	}
	return item.EventTime, fallbackKey, c.mapper(e)
}

func (c *connector) handleBatch(batch *models.Batch) error {
	if batch == nil || len(batch.Items) == 0 || c.bulk.IsClosed() {
		return nil
	}
	origItems := batch.Items
	var skipped uint64

	if c.batchMapper != nil {
		listenerTrace, shouldFinish := c.startListenerTrace()
		if shouldFinish {
			defer listenerTrace.Finish()
		}
		view := &models.Batch{
			Items: slices.Clone(origItems),
			Bytes: batch.Bytes,
		}
		mapStart := time.Now()
		var mapDur time.Duration
		mapRecorded := false
		defer func() {
			if !mapRecorded {
				mapDur = time.Since(mapStart)
			}
			c.bulk.RecordMapperDuration(mapDur)
			c.bulk.RecordSkippedEvents(skipped)
		}()
		mapped := c.batchMapper(view)
		mapDur = time.Since(mapStart)
		mapRecorded = true
		if len(mapped) > len(origItems) {
			logger.Log.Warn(
				"batch mapper returned more entries than batch items; ignoring trailing entries",
				"mapped", len(mapped),
				"items", len(origItems),
			)
		}
		c.bulk.ProcessBatch(
			len(origItems),
			func(i int) (time.Time, string, []sql.Model) {
				item := &origItems[i]
				fk := eventFallbackOrderingKey(item)
				if i >= len(mapped) || len(mapped[i]) == 0 {
					skipped++
					return item.EventTime, fk, nil
				}
				return item.EventTime, fk, mapped[i]
			},
			batch.Ack,
			batch.Commit,
		)
		return nil
	}

	var mapDur time.Duration
	var mappedCount uint64
	defer func() {
		if mappedCount > 0 {
			c.bulk.RecordSkippedEvents(skipped)
			c.bulk.RecordMapperDuration(mapDur)
		}
	}()
	c.bulk.ProcessBatch(
		len(origItems),
		func(i int) (time.Time, string, []sql.Model) {
			item := &origItems[i]
			mappedCount++
			start := time.Now()
			evTime, fk, actions := c.mapBatchItem(item)
			mapDur += time.Since(start)
			if len(actions) == 0 {
				skipped++
			}
			return evTime, fk, actions
		},
		batch.Ack,
		batch.Commit,
	)
	return nil
}

func isYAMLNullLiteral(s string) bool {
	switch s {
	case "~", "null", "Null", "NULL":
		return true
	default:
		return false
	}
}

func expandEnvInYAMLNode(node *yaml.Node) {
	if node == nil {
		return
	}
	if node.Kind == yaml.ScalarNode {
		replaced := false
		expanded := envVarPattern.ReplaceAllStringFunc(node.Value, func(match string) string {
			name := match[2 : len(match)-1]
			if val, exists := os.LookupEnv(name); exists {
				replaced = true
				return val
			}
			return match
		})
		if replaced {
			node.Value = expanded
			switch {
			case node.Style&yaml.TaggedStyle != 0:
			case node.Style == 0 && expanded != "" && expanded != "<<" &&
				!isYAMLNullLiteral(expanded) && !strings.ContainsAny(expanded, "\n\r#"):
				node.Tag = ""
			default:
				node.Tag = "!!str"
			}
		}
		return
	}
	for _, child := range node.Content {
		expandEnvInYAMLNode(child)
	}
}

func newConnectorConfigFromPath(path string) (*config.Connector, error) {
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var root yaml.Node
	if err = yaml.Unmarshal(file, &root); err != nil {
		return nil, err
	}
	expandEnvInYAMLNode(&root)

	var c config.Connector
	if root.Kind != 0 {
		if err = root.Decode(&c); err != nil {
			return nil, err
		}
	}
	return &c, nil
}

func newConfig(cf any) (*config.Connector, error) {
	switch v := cf.(type) {
	case *config.Connector:
		if v == nil {
			return nil, errors.New("config cannot be nil")
		}
		return v.Clone(), nil
	case config.Connector:
		return v.Clone(), nil
	case string:
		return newConnectorConfigFromPath(v)
	default:
		return nil, errors.New("invalid config")
	}
}

func validateCheckpointType(cpType string) error {
	switch cpType {
	case "", "manual":
		return nil
	case "auto":
		logger.Log.Warn("overriding checkpoint.type=\"auto\" with \"manual\" for at-least-once SQL delivery")
		return nil
	default:
		return fmt.Errorf("checkpoint.type: invalid value %q (expected \"manual\" or \"auto\")", cpType)
	}
}

type connectorOptions struct {
	mapper              Mapper
	batchMapper         BatchMapper
	sinkResponseHandler sql.SinkResponseHandler
	db                  *rawSql.DB
	md                  md.Metadata
	mdFunc              func(client dcpCouchbase.Client) md.Metadata
	customLogger        *slog.Logger
	metricCollectors    []prometheus.Collector
	useDefaultMapper    bool
	loggerSet           bool
	newDcpClientFn      func(*dcpConfig.Dcp, *config.Connector, int64, *connector, connectorOptions) (dcp.Dcp, error)
}

func newDcpClient(
	dcpCfg *dcpConfig.Dcp,
	cfg *config.Connector,
	maxBytes int64,
	conn *connector,
	opts connectorOptions,
) (dcp.Dcp, error) {
	batchCfg := models.BatchConfig{
		MaxEvents:     cfg.SQL.BatchSizeLimit,
		MaxBytes:      int(maxBytes),
		FlushInterval: cfg.SQL.BatchTickerDuration,
		AutoAck:       false,
	}
	if opts.loggerSet {
		return dcp.NewBatchDcpWithLogger(dcpCfg, batchCfg, conn.handleBatch, opts.customLogger)
	}
	return dcp.NewBatchDcp(dcpCfg, batchCfg, conn.handleBatch)
}

func isBuiltinDcpMetadataType(metadataType string) bool {
	switch metadataType {
	case "", dcpConfig.MetadataTypeCouchbase, dcpConfig.MetadataTypeFile, dcpConfig.MetadataTypeNoop:
		return true
	default:
		return false
	}
}

func prepareConnectorConfig(cf any, opts connectorOptions) (*config.Connector, int64, error) {
	cfg, err := newConfig(cf)
	if err != nil {
		return nil, 0, err
	}
	if !opts.useDefaultMapper && opts.mapper == nil && opts.batchMapper == nil {
		return nil, 0, errors.New("mapper cannot be nil")
	}
	cfg.ApplyDefaults()
	if opts.db == nil {
		if err := cfg.Validate(); err != nil {
			return nil, 0, err
		}
	} else if err := cfg.SQL.ValidateRuntime(); err != nil {
		return nil, 0, err
	}
	if opts.useDefaultMapper && len(cfg.SQL.CollectionTableMapping) == 0 {
		return nil, 0, errors.New("sql.collectionTableMapping: at least one mapping is required when using DefaultMapper")
	}
	maxBytes, err := config.ParseBatchByteSizeLimit(cfg.SQL.BatchByteSizeLimit)
	if err != nil {
		return nil, 0, err
	}
	if err := validateCheckpointType(cfg.Dcp.Checkpoint.Type); err != nil {
		return nil, 0, err
	}
	return cfg, maxBytes, nil
}

func attachConnectorMetadata(dcpClient dcp.Dcp, opts connectorOptions) error {
	switch {
	case opts.md != nil:
		dcpClient.SetMetadata(opts.md)
	case opts.mdFunc != nil:
		custom := opts.mdFunc(dcpClient.GetClient())
		if custom == nil {
			return errors.New("metadata func returned nil")
		}
		dcpClient.SetMetadata(custom)
	}
	return nil
}

func newConnector(cf any, opts connectorOptions) (Connector, error) {
	cfg, maxBytes, err := prepareConnectorConfig(cf, opts)
	if err != nil {
		return nil, err
	}

	// go-dcp v1.4.x clones config in GetConfig(), so Checkpoint.Type must be set
	// BEFORE constructing the DCP client for manual checkpointing to take effect.
	metadataType := strings.TrimSpace(cfg.Dcp.Metadata.Type)
	cfg.Dcp.Checkpoint.Type = "manual"
	dcpCfg := cfg.Dcp.Clone()
	if (opts.md != nil || opts.mdFunc != nil) && !isBuiltinDcpMetadataType(metadataType) {
		dcpCfg.Metadata.Type = dcpConfig.MetadataTypeNoop
	}

	conn := &connector{
		mapper:               opts.mapper,
		batchMapper:          opts.batchMapper,
		useDefaultMapper:     opts.useDefaultMapper,
		mappings:             newMappingIndex(cfg.SQL.CollectionTableMapping),
		config:               cfg,
		shutdownDrainTimeout: defaultConnectorShutdownDrainTimeout,
	}
	conn.tracerComponent.Store(tracing.NewTracerComponent())

	succeeded := false
	defer func() {
		if !succeeded {
			if conn.bulk != nil {
				conn.bulk.Close()
			}
			if conn.dcp != nil {
				conn.dcp.Close()
			}
		}
	}()

	dcpFactory := opts.newDcpClientFn
	if dcpFactory == nil {
		dcpFactory = newDcpClient
	}
	dcpClient, err := dcpFactory(dcpCfg, cfg, maxBytes, conn, opts)
	if err != nil {
		logger.Log.Error("dcp error", "error", config.SanitizeCredentialsInText(err.Error()))
		return nil, err
	}
	conn.dcp = dcpClient

	if err := attachConnectorMetadata(dcpClient, opts); err != nil {
		return nil, err
	}

	if len(opts.metricCollectors) > 0 {
		dcpClient.SetMetricCollectors(opts.metricCollectors...)
	}
	printConfiguration(cfg.SQL)

	conn.bulk, err = bulk.NewBulkWithOptions(cfg, dcpClient.Commit, bulk.Options{
		DB:                  opts.db,
		SinkResponseHandler: opts.sinkResponseHandler,
	})
	if err != nil {
		return nil, err
	}

	conn.dcp.SetEventHandler(&DcpEventHandler{
		bulk:           conn.bulk,
		isShuttingDown: conn.shuttingDown.Load,
	})

	dcpClient.SetMetricCollectors(&shutdownHookCollector{
		Collector: metric.NewMetricCollector(conn.bulk),
		onClose:   conn.beginShutdown,
	})

	if len(cfg.SQL.CollectionTableMapping) > 0 {
		mappingsCopy := slices.Clone(cfg.SQL.CollectionTableMapping)
		SetCollectionTableMappings(&mappingsCopy)
	}

	succeeded = true
	return conn, nil
}

// ConnectorBuilder configures and constructs a Connector instance.
type ConnectorBuilder struct {
	mapper              Mapper
	batchMapper         BatchMapper
	sinkResponseHandler sql.SinkResponseHandler
	db                  *rawSql.DB
	config              any
	md                  md.Metadata
	mdFunc              func(client dcpCouchbase.Client) md.Metadata
	customLogger        *slog.Logger
	metricCollectors    []prometheus.Collector
	useDefaultMapper    bool
	loggerSet           bool
}

// NewConnectorBuilder creates a builder defaulting to DefaultMapper.
// config accepts a YAML file path (string), config.Connector, or *config.Connector.
func NewConnectorBuilder(config any) ConnectorBuilder {
	return ConnectorBuilder{
		config:           config,
		mapper:           DefaultMapper,
		useDefaultMapper: true,
	}
}

// SetMapper registers a per-event mapper and overrides any previous BatchMapper.
func (c ConnectorBuilder) SetMapper(mapper Mapper) ConnectorBuilder {
	c.mapper = mapper
	c.batchMapper = nil
	c.useDefaultMapper = false
	return c
}

// SetBatchMapper registers a micro-batch mapper and overrides any previous Mapper.
func (c ConnectorBuilder) SetBatchMapper(mapper BatchMapper) ConnectorBuilder {
	c.batchMapper = mapper
	c.mapper = nil
	c.useDefaultMapper = false
	return c
}

// SetSinkResponseHandler registers per-action outcome callbacks with row-level
// fallback isolation when a multi-row batch fails.
func (c ConnectorBuilder) SetSinkResponseHandler(handler sql.SinkResponseHandler) ConnectorBuilder {
	c.sinkResponseHandler = handler
	return c
}

// SetDB supplies a pre-opened *sql.DB pool (caller retains ownership on Close).
func (c ConnectorBuilder) SetDB(db *rawSql.DB) ConnectorBuilder {
	c.db = db
	return c
}

// SetMetadata injects a custom checkpoint metadata store, clearing SetMetadataFunc.
func (c ConnectorBuilder) SetMetadata(metadata md.Metadata) ConnectorBuilder {
	c.md = metadata
	c.mdFunc = nil
	return c
}

// SetMetadataFunc injects a custom metadata factory, clearing SetMetadata.
func (c ConnectorBuilder) SetMetadataFunc(mdFunc func(client dcpCouchbase.Client) md.Metadata) ConnectorBuilder {
	c.mdFunc = mdFunc
	c.md = nil
	return c
}

// SetLogger passes a custom *slog.Logger to go-dcp during Build() without
// prematurely mutating the global logger.
func (c ConnectorBuilder) SetLogger(l *slog.Logger) ConnectorBuilder {
	c.customLogger = l
	c.loggerSet = true
	return c
}

// SetMetricCollectors registers additional Prometheus collectors on /metrics.
func (c ConnectorBuilder) SetMetricCollectors(collectors ...prometheus.Collector) ConnectorBuilder {
	c.metricCollectors = append(slices.Clone(c.metricCollectors), collectors...)
	return c
}

// Build validates configuration, initializes DCP and SQL connections, and returns a Connector.
func (c ConnectorBuilder) Build() (Connector, error) {
	return newConnector(c.config, connectorOptions{
		mapper:              c.mapper,
		batchMapper:         c.batchMapper,
		sinkResponseHandler: c.sinkResponseHandler,
		db:                  c.db,
		md:                  c.md,
		mdFunc:              c.mdFunc,
		customLogger:        c.customLogger,
		metricCollectors:    c.metricCollectors,
		useDefaultMapper:    c.useDefaultMapper,
		loggerSet:           c.loggerSet,
	})
}

func printConfiguration(cfg config.SQL) {
	configJSON, err := json.Marshal(cfg)
	if err != nil {
		logger.Log.Error("error while marshaling sql configuration", "error", err)
		return
	}
	dst := &bytes.Buffer{}
	if err := json.Compact(dst, configJSON); err != nil {
		logger.Log.Error("error while formatting sql configuration", "error", err)
		return
	}
	logger.Log.Info("using sql config", "config", dst.String())
}
