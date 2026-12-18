package bulk

import (
	"context"
	rawSql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Trendyol/go-dcp-sql/config"
	dcpSQL "github.com/Trendyol/go-dcp-sql/sql"
	"github.com/Trendyol/go-dcp/models"
)

type recordedExec struct {
	query string
	inTx  bool
	args  []driver.NamedValue
}

type mockDBState struct {
	mu          sync.Mutex
	execFn      func(ctx context.Context, query string, args []driver.NamedValue, inTx bool) (int64, error)
	pingErr     error
	beginErr    error
	commitErr   error
	execs       []recordedExec
	begins      int
	commits     int
	rollbacks   int
	rowsAffErr  error
	closedConns atomic.Int32
}

func (s *mockDBState) reset() {
	s.mu.Lock()
	s.execFn = nil
	s.pingErr = nil
	s.beginErr = nil
	s.commitErr = nil
	s.execs = nil
	s.begins = 0
	s.commits = 0
	s.rollbacks = 0
	s.rowsAffErr = nil
	s.mu.Unlock()
}

type mockDriver struct{}

var (
	mockDriversMu sync.Mutex
	mockStates    = map[string]*mockDBState{}
)

func openMockDB(t *testing.T) (*rawSql.DB, *mockDBState) {
	t.Helper()
	st := &mockDBState{}
	name := fmt.Sprintf("mock-%d", time.Now().UnixNano())
	mockDriversMu.Lock()
	mockStates[name] = st
	mockDriversMu.Unlock()
	db, err := rawSql.Open("dcpsql_bulk_mock", name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		mockDriversMu.Lock()
		delete(mockStates, name)
		mockDriversMu.Unlock()
	})
	return db, st
}

func (mockDriver) Open(name string) (driver.Conn, error) {
	mockDriversMu.Lock()
	st := mockStates[name]
	mockDriversMu.Unlock()
	if st == nil {
		return nil, errors.New("unknown mock state")
	}
	return &mockConn{st: st}, nil
}

type mockConn struct {
	st   *mockDBState
	inTx bool
}

func (*mockConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *mockConn) Close() error {
	c.st.closedConns.Add(1)
	return nil
}

func (c *mockConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *mockConn) BeginTx(_ context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.st.mu.Lock()
	defer c.st.mu.Unlock()
	if c.st.beginErr != nil {
		return nil, c.st.beginErr
	}
	c.st.begins++
	c.inTx = true
	return &mockTx{conn: c}, nil
}

func (c *mockConn) Ping(context.Context) error {
	c.st.mu.Lock()
	err := c.st.pingErr
	c.st.mu.Unlock()
	return err
}

func (c *mockConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.st.mu.Lock()
	fn := c.st.execFn
	inTx := c.inTx
	rowsErr := c.st.rowsAffErr
	cpArgs := append([]driver.NamedValue(nil), args...)
	c.st.execs = append(c.st.execs, recordedExec{query: query, inTx: inTx, args: cpArgs})
	c.st.mu.Unlock()

	if fn != nil {
		n, err := fn(ctx, query, cpArgs, inTx)
		if err != nil {
			return nil, err
		}
		return mockResult{rows: n, err: rowsErr}, nil
	}
	return mockResult{rows: 1, err: rowsErr}, nil
}

type mockTx struct{ conn *mockConn }

func (tx *mockTx) Commit() error {
	tx.conn.st.mu.Lock()
	defer tx.conn.st.mu.Unlock()
	tx.conn.inTx = false
	if tx.conn.st.commitErr != nil {
		return tx.conn.st.commitErr
	}
	tx.conn.st.commits++
	return nil
}

func (tx *mockTx) Rollback() error {
	tx.conn.st.mu.Lock()
	defer tx.conn.st.mu.Unlock()
	tx.conn.inTx = false
	tx.conn.st.rollbacks++
	return nil
}

type mockResult struct {
	rows int64
	err  error
}

func (r mockResult) LastInsertId() (int64, error) { return 0, nil }
func (r mockResult) RowsAffected() (int64, error) { return r.rows, r.err }

type fakeStateError struct {
	code string
	msg  string
}

func (e fakeStateError) Error() string    { return e.msg }
func (e fakeStateError) SQLState() string { return e.code }

func init() {
	rawSql.Register("dcpsql_bulk_mock", mockDriver{})
}

type testResponseHandler struct {
	mu        sync.Mutex
	inited    bool
	successes []*dcpSQL.SinkResponseHandlerContext
	errors    []*dcpSQL.SinkResponseHandlerContext
	onErrFn   func(*dcpSQL.SinkResponseHandlerContext)
}

func (h *testResponseHandler) OnInit(*dcpSQL.SinkResponseHandlerInitContext) {
	h.mu.Lock()
	h.inited = true
	h.mu.Unlock()
}

func (h *testResponseHandler) OnSuccess(ctx *dcpSQL.SinkResponseHandlerContext) {
	h.mu.Lock()
	h.successes = append(h.successes, ctx)
	h.mu.Unlock()
}

func (h *testResponseHandler) OnError(ctx *dcpSQL.SinkResponseHandlerContext) {
	h.mu.Lock()
	h.errors = append(h.errors, ctx)
	fn := h.onErrFn
	h.mu.Unlock()
	if fn != nil {
		fn(ctx)
	}
}

func baseTestCfg(conc int) *config.Connector {
	c := &config.Connector{
		SQL: config.SQL{
			DriverName:          "postgres",
			BatchSizeLimit:      100,
			BatchByteSizeLimit:  "1mb",
			BatchTickerDuration: 50 * time.Millisecond,
			ConcurrentRequest:   conc,
			QueryTimeout:        2 * time.Second,
			ConnectTimeout:      2 * time.Second,
		},
	}
	c.ApplyDefaults()
	return c
}

func TestCoalesceActionsDedupOrderAndParamLimit(t *testing.T) {
	items := []actionItem{
		{model: dcpSQL.NewUpsert("public.docs", []string{"id", "val"}, []any{"k1", "v1"}, []string{"id"})},
		{model: dcpSQL.NewUpsert("public.docs", []string{"id", "val"}, []any{"k2", "v2"}, []string{"id"})},
		// Duplicate conflict key k1 inside same run keeps latest "v3".
		{model: dcpSQL.NewUpsert("public.docs", []string{"id", "val"}, []any{"k1", "v3"}, []string{"id"})},
		// Delete breaks the Upsert run and deduplicates duplicate k2 deletes.
		{model: dcpSQL.NewDelete("public.docs", []string{"id"}, []any{"k2"})},
		{model: dcpSQL.NewDelete("public.docs", []string{"id"}, []any{"k2"})},
		{model: dcpSQL.NewDelete("public.docs", []string{"id"}, []any{"k3"})},
		// Insert run.
		{model: dcpSQL.NewInsert("public.audit", []string{"id", "msg"}, []any{"1", "a"})},
		{model: dcpSQL.NewInsert("public.audit", []string{"id", "msg"}, []any{"2", "b"})},
		// Update + Raw stay in order.
		{model: dcpSQL.NewUpdate("public.docs", []string{"val"}, []any{"x"}, []string{"id"}, []any{"k9"})},
		{model: &dcpSQL.Raw{Query: "SELECT $1", Args: []any{1}, Table: "public.docs"}},
		{model: nil},
	}
	stmts, err := coalesceActions(dcpSQL.DialectPostgres, 100, items)
	if err != nil {
		t.Fatal(err)
	}
	if len(stmts) != 5 {
		t.Fatalf("expected 5 coalesced statements, got %d", len(stmts))
	}
	// First statement has 2 deduplicated rows (k1->v3, k2->v2), covering 3 source items.
	if stmts[0].kind != actionKindUpsert || len(stmts[0].execArgs.Args) != 4 || stmts[0].execArgs.Args[1] != "v3" || len(stmts[0].sourceItems) != 3 {
		t.Fatalf("unexpected deduped upsert: %+v args=%v", stmts[0], stmts[0].execArgs.Args)
	}
	// Second statement is DELETE ... IN ($1, $2) for k2, k3 covering 3 source items.
	if stmts[1].kind != actionKindDelete || len(stmts[1].execArgs.Args) != 2 || len(stmts[1].sourceItems) != 3 {
		t.Fatalf("unexpected deduped delete: %+v", stmts[1])
	}
	// Third statement is 2-row INSERT.
	if stmts[2].kind != actionKindInsert || len(stmts[2].execArgs.Args) != 4 {
		t.Fatalf("unexpected insert stmt: %+v", stmts[2])
	}

	// Parameter ceiling splits 3 upserts (2 params each) with maxParams=4 into 2 statements.
	splitItems := []actionItem{
		{model: dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{"1", "a"}, []string{"id"})},
		{model: dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{"2", "b"}, []string{"id"})},
		{model: dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{"3", "c"}, []string{"id"})},
	}
	splitStmts, err := coalesceActions(dcpSQL.DialectPostgres, 4, splitItems)
	if err != nil || len(splitStmts) != 2 {
		t.Fatalf("expected 2 statements under maxParams=4, got %d err=%v", len(splitStmts), err)
	}

	// Empty Raw query errors cleanly.
	if _, err := coalesceActions(dcpSQL.DialectPostgres, 100, []actionItem{{model: &dcpSQL.Raw{Query: "   "}}}); err == nil {
		t.Fatal("expected error for empty raw query")
	}
}

func TestClassifySQLErrorAndRetryBackoff(t *testing.T) {
	cases := []struct {
		err       error
		want      string
		retryable bool
	}{
		{context.Canceled, errReasonCanceled, false},
		{context.DeadlineExceeded, errReasonTimeout, true},
		{driver.ErrBadConn, errReasonConnection, true},
		{fakeStateError{code: "40P01", msg: "err"}, errReasonDeadlock, true},
		{fakeStateError{code: "40001", msg: "err"}, errReasonSerialization, true},
		{fakeStateError{code: "55P03", msg: "err"}, errReasonLockTimeout, true},
		{fakeStateError{code: "08006", msg: "err"}, errReasonConnection, true},
		{fakeStateError{code: "23505", msg: "err"}, errReasonConstraint, false},
		{fakeStateError{code: "42601", msg: "err"}, errReasonSyntax, false},
		{errors.New("pq: deadlock detected"), errReasonDeadlock, true},
		{errors.New("could not serialize access due to concurrent update"), errReasonSerialization, true},
		{errors.New("SQLITE_BUSY: database is locked"), errReasonLockTimeout, true},
		{errors.New("server has gone away"), errReasonConnection, true},
		{errors.New("duplicate key value violates unique constraint"), errReasonConstraint, false},
		{errors.New("syntax error at or near SELECT"), errReasonSyntax, false},
		{errors.New("unusual error"), errReasonOther, false},
	}
	for _, tc := range cases {
		r, retry := classifySQLError(tc.err)
		if r != tc.want || retry != tc.retryable {
			t.Fatalf("classifySQLError(%v) = (%q,%v), want (%q,%v)", tc.err, r, retry, tc.want, tc.retryable)
		}
	}

	d := retryBackoffDuration(2, 10*time.Millisecond, 50*time.Millisecond)
	if d < 20*time.Millisecond || d > 40*time.Millisecond {
		t.Fatalf("expected backoff in [20ms, 40ms], got %v", d)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepWithContext(canceled, time.Second) {
		t.Fatal("expected sleepWithContext false on canceled ctx")
	}
}

func TestSingleStatementSkipsTxAndMultiStatementUsesTxWhenUseTransactionsEnabled(t *testing.T) {
	db, st := openMockDB(t)
	var commits atomic.Int32
	on := true
	cfg := baseTestCfg(1)
	cfg.SQL.UseTransactions = &on
	cfg.Dcp.Checkpoint.Type = "manual"
	b, err := NewBulkWithOptions(cfg, func() { commits.Add(1) }, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Single coalesced statement skips BeginTx/Commit round-trips.
	var acked bool
	b.ProcessBatch(3, func(i int) (time.Time, string, []dcpSQL.Model) {
		k := fmt.Sprintf("k-%d", i)
		return time.Now(), k, []dcpSQL.Model{
			dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{k, "val"}, []string{"id"}),
		}
	}, func() { acked = true }, nil)

	if !acked || commits.Load() != 1 {
		t.Fatalf("expected acked=true commits=1, got acked=%v commits=%d", acked, commits.Load())
	}
	st.mu.Lock()
	if len(st.execs) != 1 || st.begins != 0 || st.commits != 0 {
		t.Fatalf("expected 1 single-RTT exec without tx, got execs=%d begins=%d commits=%d", len(st.execs), st.begins, st.commits)
	}
	st.mu.Unlock()

	// Mixed upsert + delete triggers atomic BeginTx/Commit.
	st.reset()
	b.ProcessBatch(2, func(i int) (time.Time, string, []dcpSQL.Model) {
		if i == 0 {
			return time.Now(), "a", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{"a", "1"}, []string{"id"})}
		}
		return time.Now(), "b", []dcpSQL.Model{dcpSQL.NewDelete("docs", []string{"id"}, []any{"b"})}
	}, nil, nil)
	st.mu.Lock()
	if len(st.execs) != 2 || st.begins != 1 || st.commits != 1 {
		t.Fatalf("expected 2 tx execs, got execs=%d begins=%d commits=%d", len(st.execs), st.begins, st.commits)
	}
	st.mu.Unlock()
}

func TestRetryRecoveryAndSinkResponseHandlerIsolation(t *testing.T) {
	db, st := openMockDB(t)
	cfg := baseTestCfg(1)
	cfg.SQL.Retry = config.Retry{
		Enabled:         true,
		MaxRetries:      3,
		InitialInterval: time.Millisecond,
		MaxInterval:     5 * time.Millisecond,
	}
	var attempts atomic.Int32
	st.execFn = func(_ context.Context, _ string, _ []driver.NamedValue, _ bool) (int64, error) {
		if attempts.Add(1) <= 2 {
			return 0, fakeStateError{code: "40P01", msg: "deadlock detected"}
		}
		return 2, nil
	}
	b, err := NewBulkWithOptions(cfg, nil, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	b.ProcessBatch(2, func(i int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), fmt.Sprintf("k%d", i), []dcpSQL.Model{
			dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{fmt.Sprintf("k%d", i), "ok"}, []string{"id"}),
		}
	}, nil, nil)
	snap := b.SnapshotMetrics()
	if snap.RetryDeadlockTotal != 2 || snap.BulkRequestSuccessTotal != 1 || snap.RowsAffectedTotal != 2 {
		t.Fatalf("unexpected retry metrics: retry=%d ok=%d rows=%d", snap.RetryDeadlockTotal, snap.BulkRequestSuccessTotal, snap.RowsAffectedTotal)
	}
	b.Close()

	// SinkResponseHandler isolates 1 failing row inside a 3-row multi-row batch.
	st.reset()
	st.execFn = func(_ context.Context, _ string, args []driver.NamedValue, _ bool) (int64, error) {
		for _, a := range args {
			if s, ok := a.Value.(string); ok && s == "BAD" {
				return 0, fakeStateError{code: "23514", msg: "check constraint failed"}
			}
		}
		return 1, nil
	}
	handler := &testResponseHandler{}
	bh, err := NewBulkWithOptions(baseTestCfg(1), nil, Options{DB: db, SinkResponseHandler: handler})
	if err != nil {
		t.Fatal(err)
	}
	var acked bool
	vals := []string{"GOOD1", "BAD", "GOOD2"}
	bh.ProcessBatch(3, func(i int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), fmt.Sprintf("r%d", i), []dcpSQL.Model{
			dcpSQL.NewUpsert("docs", []string{"id", "v"}, []any{fmt.Sprintf("r%d", i), vals[i]}, []string{"id"}),
		}
	}, func() { acked = true }, nil)
	if !handler.inited || !acked || len(handler.successes) != 2 || len(handler.errors) != 1 {
		t.Fatalf("unexpected handler outcome: inited=%v acked=%v ok=%d err=%d",
			handler.inited, acked, len(handler.successes), len(handler.errors))
	}
	if bh.SnapshotMetrics().FallbackIsolationTotal != 1 {
		t.Fatalf("expected fallbackIsolationTotal=1")
	}
	bh.Close()

	// Non-tx mode: already committed statements are NOT re-executed on fallback isolation.
	st.reset()
	off := false
	cfgNoTx := baseTestCfg(1)
	cfgNoTx.SQL.UseTransactions = &off
	var insertExecs atomic.Int32
	st.execFn = func(_ context.Context, q string, _ []driver.NamedValue, _ bool) (int64, error) {
		if strings.HasPrefix(q, "INSERT") {
			insertExecs.Add(1)
			return 1, nil
		}
		return 0, fakeStateError{code: "23503", msg: "foreign key violation"}
	}
	hNoTx := &testResponseHandler{}
	bNoTx, err := NewBulkWithOptions(cfgNoTx, nil, Options{DB: db, SinkResponseHandler: hNoTx})
	if err != nil {
		t.Fatal(err)
	}
	bNoTx.ProcessBatch(2, func(i int) (time.Time, string, []dcpSQL.Model) {
		if i == 0 {
			return time.Now(), "1", []dcpSQL.Model{dcpSQL.NewInsert("docs", []string{"id"}, []any{"1"})}
		}
		return time.Now(), "2", []dcpSQL.Model{dcpSQL.NewDelete("docs", []string{"id"}, []any{"2"})}
	}, nil, nil)
	if insertExecs.Load() != 1 || len(hNoTx.successes) != 1 || len(hNoTx.errors) != 1 {
		t.Fatalf("expected committed insert NOT replayed: insertExecs=%d ok=%d err=%d",
			insertExecs.Load(), len(hNoTx.successes), len(hNoTx.errors))
	}
	bNoTx.Close()
}

func TestPipelinedOrderingFIFOAndShutdownSafety(t *testing.T) {
	db, st := openMockDB(t)
	gate1 := make(chan struct{})
	started1 := make(chan struct{})
	st.execFn = func(_ context.Context, _ string, args []driver.NamedValue, _ bool) (int64, error) {
		if len(args) > 0 && args[0].Value == "b1" {
			close(started1)
			<-gate1
		}
		return 1, nil
	}

	b, err := NewBulkWithOptions(baseTestCfg(4), nil, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}

	var ackMu sync.Mutex
	var ackOrder []string
	recordAck := func(label string) func() {
		return func() {
			ackMu.Lock()
			ackOrder = append(ackOrder, label)
			ackMu.Unlock()
		}
	}

	b.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), "shared", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"b1"}, []string{"id"})}
	}, recordAck("b1"), nil)
	<-started1

	// Batch 2 on a DIFFERENT key finishes immediately, but its ack must wait FIFO behind b1.
	b.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), "other", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"b2"}, []string{"id"})}
	}, recordAck("b2"), nil)

	// Batch 3 on SAME key "shared" blocks until b1 releases activeKeys.
	doneB3 := make(chan struct{})
	go func() {
		defer close(doneB3)
		b.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
			return time.Now(), "shared", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"b3"}, []string{"id"})}
		}, recordAck("b3"), nil)
	}()
	for range 3 {
		time.Sleep(10 * time.Millisecond)
		b.pipeline.wake()
	}
	close(gate1)
	<-doneB3
	b.Drain()

	if strings.Join(ackOrder, ",") != "b1,b2,b3" {
		t.Fatalf("expected strict FIFO ack order b1,b2,b3, got %v", ackOrder)
	}
	if got := b.SnapshotMetrics().PipelineKeyConflictWaitTotal; got != 1 {
		t.Fatalf("expected keyConflictWaitTotal=1 despite spurious wakes, got %d", got)
	}
	b.Close()

	// Finite mode DeadlineExceeded without explicit Close latches fatal; non-finite treats as cancel.
	st.reset()
	st.execFn = func(context.Context, string, []driver.NamedValue, bool) (int64, error) {
		return 0, context.DeadlineExceeded
	}
	bf, err := NewBulkWithOptions(baseTestCfg(1), nil, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	bf.finiteMode = true
	bf.MarkShuttingDown()
	bf.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), "k", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"k"}, []string{"id"})}
	}, nil, nil)
	if bf.TakeFatalErr() == nil {
		t.Fatal("expected finite mode DeadlineExceeded latched as fatal")
	}
	bf.Close()

	bnf, err := NewBulkWithOptions(baseTestCfg(1), nil, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	bnf.MarkShuttingDown()
	bnf.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), "k", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"k"}, []string{"id"})}
	}, nil, nil)
	if bnf.TakeFatalErr() != nil {
		t.Fatal("expected non-finite shutdown DeadlineExceeded treated as cancellation")
	}
	bnf.Close()

	// rotateFullSlot panic must NOT double-recycle the same *batchSlot.
	st.reset()
	cfgRot := baseTestCfg(2)
	cfgRot.SQL.BatchSizeLimit = 1
	br, err := NewBulkWithOptions(cfgRot, nil, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic on preexisting fatalErr during rotate")
			}
		}()
		br.ProcessBatch(2, func(i int) (time.Time, string, []dcpSQL.Model) {
			if i == 1 {
				br.pipeline.mu.Lock()
				br.pipeline.fatalErr = errors.New("async boom")
				br.pipeline.mu.Unlock()
			}
			return time.Now(), fmt.Sprintf("k%d", i), []dcpSQL.Model{
				dcpSQL.NewUpsert("docs", []string{"id"}, []any{fmt.Sprintf("k%d", i)}, []string{"id"}),
			}
		}, nil, nil)
	}()
	br.pipeline.mu.Lock()
	seen := map[*batchSlot]bool{}
	for _, s := range br.pipeline.freeSlots {
		if seen[s] {
			br.pipeline.mu.Unlock()
			t.Fatal("duplicate *batchSlot in freeSlots")
		}
		seen[s] = true
	}
	br.pipeline.mu.Unlock()
	br.Close()
}

func TestLegacyAddActionsTickerAndNilGuards(t *testing.T) {
	var nilBulk *Bulk
	if nilBulk.DB() != nil || !nilBulk.IsClosed() || nilBulk.IsShuttingDown() || nilBulk.IsStopping() || nilBulk.TakeFatalErr() != nil {
		t.Fatal("unexpected nil Bulk responses")
	}
	nilBulk.StartBulk()
	nilBulk.FlushActions()
	nilBulk.FlushPendingCommit()
	nilBulk.Drain()
	nilBulk.Close()
	nilBulk.RecordSkippedEvents(1)
	nilBulk.RecordMapperDuration(time.Millisecond)
	_ = nilBulk.GetMetric()
	_ = nilBulk.SnapshotMetrics()

	db, st := openMockDB(t)
	cfg := baseTestCfg(1)
	cfg.SQL.BatchSizeLimit = 2
	cfg.SQL.BatchTickerDuration = 20 * time.Millisecond
	cfg.Dcp.Checkpoint.Type = "manual"

	var commits atomic.Int32
	b, err := NewBulkWithOptions(cfg, func() { commits.Add(1) }, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	b.StartBulk()

	var acks atomic.Int32
	lctx := &models.ListenerContext{Ack: func() { acks.Add(1) }}
	b.AddActions(lctx, time.Now(), []dcpSQL.Model{
		dcpSQL.NewUpsert("docs", []string{"id"}, []any{"1"}, []string{"id"}),
	})
	// Rebalance drops buffered legacy items safely.
	b.PrepareStartRebalancing()
	b.AddActions(lctx, time.Now(), []dcpSQL.Model{
		dcpSQL.NewUpsert("docs", []string{"id"}, []any{"ignored"}, []string{"id"}),
	})
	b.PrepareEndRebalancing()

	b.AddActions(lctx, time.Now(), []dcpSQL.Model{
		dcpSQL.NewUpsert("docs", []string{"id"}, []any{"2"}, []string{"id"}),
		dcpSQL.NewUpsert("docs", []string{"id"}, []any{"3"}, []string{"id"}),
	})
	b.FlushActions()
	b.Close()
	if acks.Load() != 1 || commits.Load() < 1 {
		t.Fatalf("expected ack=1 commits>=1, got ack=%d commits=%d", acks.Load(), commits.Load())
	}
	st.mu.Lock()
	if len(st.execs) == 0 {
		t.Fatal("expected SQL execution")
	}
	st.mu.Unlock()

	// In default auto checkpoint mode, Bulk acknowledges without invoking manual Commit().
	var autoCommits atomic.Int32
	autoCfg := baseTestCfg(1)
	autoBulk, err := NewBulkWithOptions(autoCfg, func() { autoCommits.Add(1) }, Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	var autoAcks atomic.Int32
	autoBulk.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return time.Now(), "k1", []dcpSQL.Model{dcpSQL.NewUpsert("docs", []string{"id"}, []any{"1"}, []string{"id"})}
	}, func() { autoAcks.Add(1) }, func() { autoCommits.Add(1) })
	autoBulk.FlushPendingCommit()
	autoBulk.Close()
	if autoAcks.Load() != 1 || autoCommits.Load() != 0 {
		t.Fatalf("auto checkpoint mode: expected acks=1 commits=0, got acks=%d commits=%d", autoAcks.Load(), autoCommits.Load())
	}
}

func TestBulkEstimationHelpersAndLifecycleFlags(t *testing.T) {
	// Verify estimateModelBytes across Insert, Upsert, Update, Delete, Raw, nil, and diverse arg types.
	now := time.Now()
	args := []any{
		nil,
		"hello",
		[]byte("world"),
		true,
		int(1), int8(2), int16(3), int32(4), int64(5),
		uint(1), uint8(2), uint16(3), uint32(4), uint64(5),
		float32(1.5), float64(2.5),
		now,
		struct{ X int }{X: 7},
	}
	for _, m := range []dcpSQL.Model{
		nil,
		&dcpSQL.Raw{Table: "t", Query: "SELECT 1", Args: args},
		dcpSQL.NewInsert("t", []string{"c"}, []any{"v"}),
		dcpSQL.NewUpsert("t", []string{"id", "v"}, []any{"k", []byte("val")}, []string{"id"}, "v"),
		dcpSQL.NewUpdate("t", []string{"v"}, []any{int64(9)}, []string{"id"}, []any{"k"}),
		dcpSQL.NewDelete("t", []string{"id"}, []any{"k"}),
	} {
		if n := estimateModelBytes(m); m != nil && n <= 0 {
			t.Fatalf("expected positive estimated bytes for %T, got %d", m, n)
		}
	}
	if estimateModelBytes(nil) != 0 {
		t.Fatal("expected 0 bytes for nil model")
	}

	// Verify NewBulk (legacy constructor) owns & closes DB and lifecycle flags toggle cleanly.
	ownedName := fmt.Sprintf("owned-%d", time.Now().UnixNano())
	mockDriversMu.Lock()
	mockStates[ownedName] = &mockDBState{}
	mockDriversMu.Unlock()
	t.Cleanup(func() {
		mockDriversMu.Lock()
		delete(mockStates, ownedName)
		mockDriversMu.Unlock()
	})
	cfg := &config.Connector{
		SQL: config.SQL{
			DriverName: "dcpsql_bulk_mock",
			Dialect:    config.DialectPostgres,
			DSN:        ownedName,
		},
	}
	cfg.ApplyDefaults()
	owned, err := NewBulk(cfg, nil)
	if err != nil {
		t.Fatalf("NewBulk: %v", err)
	}
	if owned.DB() == nil {
		t.Fatal("expected non-nil owned DB")
	}
	owned.SetStopping(true)
	if !owned.IsStopping() {
		t.Fatal("expected IsStopping=true")
	}
	owned.SetStopping(false)
	owned.SetForceCommit(true)
	owned.SetForceCommit(false)
	owned.MarkExplicitClose()
	owned.Close()
	owned.CloseDB()

	// Verify invalid typed model triggers uncompiled error reporting to SinkResponseHandler.
	db, _ := openMockDB(t)
	h := &testResponseHandler{}
	b, err := NewBulkWithOptions(baseTestCfg(1), nil, Options{DB: db, SinkResponseHandler: h})
	if err != nil {
		t.Fatal(err)
	}
	bad := &dcpSQL.Upsert{Table: "bad;table", Columns: []string{"id"}, Values: []any{"1"}, ConflictColumns: []string{"id"}}
	b.ProcessBatch(1, func(int) (time.Time, string, []dcpSQL.Model) {
		return now, "k1", []dcpSQL.Model{bad}
	}, nil, nil)
	b.Drain()
	h.mu.Lock()
	errCount := len(h.errors)
	h.mu.Unlock()
	if errCount != 1 {
		t.Fatalf("expected 1 SinkResponseHandler error for invalid model, got %d", errCount)
	}
	// External DB must not be closed by CloseDB.
	b.Close()
	b.CloseDB()
	if err := db.Ping(); err != nil {
		t.Fatalf("expected external DB to remain open, got %v", err)
	}
}
