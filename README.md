# Go Dcp SQL

[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Trendyol/go-dcp-sql/badge)](https://scorecard.dev/viewer/?uri=github.com/Trendyol/go-dcp-sql) [![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Trendyol/go-dcp-sql/badges/coverage.json)](https://github.com/Trendyol/go-dcp-sql/actions/workflows/build.yml) [![Go Reference](https://pkg.go.dev/badge/github.com/Trendyol/go-dcp-sql.svg)](https://pkg.go.dev/github.com/Trendyol/go-dcp-sql) [![Go Report Card](https://goreportcard.com/badge/github.com/Trendyol/go-dcp-sql)](https://goreportcard.com/report/github.com/Trendyol/go-dcp-sql)

Stream documents from Couchbase DCP to relational SQL databases in near real-time with [go-dcp](https://github.com/Trendyol/go-dcp) (`BatchConsumer`, at-least-once ack-gated checkpoints).

The root module is **driver-agnostic** — blank-import any `database/sql` driver in your app (`lib/pq`, `pgx/v5/stdlib`, `go-sql-driver/mysql`, `mattn/go-sqlite3`, `modernc.org/sqlite`, `microsoft/go-mssqldb`, etc.).

## Features

* **Multi-row coalescing** for contiguous `Upsert`, `Insert`, and `Delete` actions (with duplicate conflict-key deduplication to avoid PostgreSQL `SQLSTATE 21000`).
* **Pipelined concurrent writes** (`concurrentRequest: 4`) preserving per-`(table, key)` ordering and FIFO offset acknowledgment.
* **Optional atomic transactions & single-RTT optimization**: enable `sql.useTransactions: true` to wrap multi-statement batches in `BEGIN`/`COMMIT`; single coalesced statements always skip explicit transaction round trips.
* **4 SQL dialects**: PostgreSQL, MySQL / MariaDB, SQLite, and SQL Server.
* **Typed & raw models**: `sql.Insert`, `sql.Upsert`, `sql.Update`, `sql.Delete`, and `sql.Raw` (`DefaultMapper` emits typed `Upsert`/`Delete` models automatically).
* **Resilience**: optional jittered retries for transient SQL errors (`sql.retry.*`), row-level failure isolation via `SinkResponseHandler`, and 15s bounded shutdown drain.
* **Shared `*sql.DB` pool**: accessible via `event.DB`, `connector.GetSQLClient()`, or injected with `SetDB`.
* **Hardened config**: strict SQL identifier validation, safe YAML `${ENV_VAR}` scalar expansion, and redacted credential/DSN logging.
* **Horizontal scaling & observability**: all `go-dcp` membership strategies plus 26 SQL-specific Prometheus metrics (including `sql.DBStats` pool telemetry).

## Benchmarks

**31,591** `travel-sample` JSON docs (`1,145 B` avg, `34.5 MiB` total), Couchbase `8.0.4` → PostgreSQL `17` (`fsync=on`, `lib/pq`, Ryzen 9 7945HX 8 vCPU, `Go 1.26.0`, non-`-race`). Coalesced rows are 5-run medians with `TRUNCATE TABLE` + `CHECKPOINT` between runs.

| Configuration (`mode` / `batch` / `conc` / `tx` / `prio`) | Time | Throughput | Speedup | Peak Heap | Total Alloc |
|:---|:---:|:---:|:---:|:---:|:---:|
| Legacy `v0.1.0`-style (`raw` / `1` / `c1` / `off` / `low`) | 51.124s | 618 /s | 1.0× | 32.8 MiB | 8,176.2 MiB |
| Raw SQL in tx (`raw` / `1000` / `c4` / `on` / `high`) | 5.108s | 6,185 /s | 10.0× | 101.7 MiB | 397.0 MiB |
| Coalesced sync (`upsert` / `1000` / `c1` / `on` / `high`) | 2.911s | 10,851 /s | 17.6× | 46.0 MiB | 536.6 MiB |
| **Coalesced (`upsert` / `1000` / `c4` / `on` / `high`)** | **0.658s** | **48,037 /s** | **77.7×** | **105.3 MiB** | **538.4 MiB** |
| High concurrency (`upsert` / `1000` / `c8` / `on` / `high`) | **0.579s** | **54,563 /s** | **88.3×** | 166.0 MiB | 537.2 MiB |

<details>
<summary>Full tuning matrix</summary>

| Configuration (`mode` / `batch` / `conc` / `tx` / `prio`) | Time | Throughput | Speedup | Peak Heap | Total Alloc |
|:---|:---:|:---:|:---:|:---:|:---:|
| Raw SQL sync (`raw` / `1000` / `c1` / `on` / `high`, 3 runs) | 16.822s | 1,878 /s | 3.0× | 40.2 MiB | 401.9 MiB |
| Coalesced (`upsert` / `250` / `c1` / `on` / `high`) | 2.510s | 12,586 /s | 20.4× | 34.1 MiB | 427.9 MiB |
| Coalesced (`upsert` / `1000` / `c2` / `on` / `high`) | 1.671s | 18,908 /s | 30.6× | 76.0 MiB | 536.8 MiB |
| Coalesced (`upsert` / `500` / `c4` / `on` / `high`) | 0.820s | 38,515 /s | 62.3× | 71.0 MiB | 499.1 MiB |
| Coalesced low prio (`upsert` / `1000` / `c4` / `on` / `low`) | 0.844s | 37,437 /s | 60.6× | 83.3 MiB | 537.4 MiB |
| Coalesced (`upsert` / `2000` / `c4` / `on` / `high`) | 0.738s | 42,782 /s | 69.2× | 171.4 MiB | 574.0 MiB |
| Coalesced (`upsert` / `4000` / `c4` / `on` / `high`, 3 runs) | 1.009s | 31,299 /s | 50.6× | 353.5 MiB | 593.3 MiB |

</details>

## Quick Start

```go
package main

import (
	dcpsql "github.com/Trendyol/go-dcp-sql"
	"github.com/Trendyol/go-dcp-sql/couchbase"
	"github.com/Trendyol/go-dcp-sql/sql"
	_ "github.com/lib/pq"
)

func mapper(event couchbase.Event) []sql.Model {
	key := string(event.Key)
	if event.IsMutated {
		u := sql.NewUpsert("public.example_table", []string{"id", "name"}, []any{key, string(event.Value)}, []string{"id"}, "name")
		u.Key = key
		return []sql.Model{u}
	}
	if event.IsDeleted || event.IsExpired {
		d := sql.NewDelete("public.example_table", []string{"id"}, []any{key})
		d.Key = key
		return []sql.Model{d}
	}
	return nil
}

func main() {
	c, err := dcpsql.NewConnectorBuilder("config.yml").SetMapper(mapper).Build() // omit SetMapper to use DefaultMapper
	if err != nil {
		panic(err)
	}
	defer c.Close()
	c.Start()
}
```

Examples: [Default Mapper](example/default-mapper/main.go) · [Simple Custom Mapper](example/simple/main.go)

**Builder options:** `SetMapper` · `SetBatchMapper` · `SetSinkResponseHandler` · `SetDB` · `SetMetadata` / `SetMetadataFunc` · `SetLogger` · `SetMetricCollectors` (plus `connector.GetSQLClient()`).

> Implement `sql.SinkResponseHandler` (`OnInit`, `OnSuccess`, `OnError`) to isolate bad rows on batch failure — valid rows commit and only offending rows trigger `OnError` (panic inside `OnError` to abort without acking).

## Supported Dialects

Inferred from `sql.driverName` unless `sql.dialect` is set:

| Dialect | Aliases | Quoting | Placeholders | Default `maxParamsPerQuery` | Upsert Syntax |
|:---|:---|:---:|:---:|:---:|:---|
| `postgres` | `postgresql`, `pg`, `pgx` | `"id"` | `$1` | `65000` | `ON CONFLICT (...) DO UPDATE / DO NOTHING` |
| `mysql` | `mariadb` | `` `id` `` | `?` | `65000` | `ON DUPLICATE KEY UPDATE` |
| `sqlite` | `sqlite3` | `"id"` | `?` | `32000` | `ON CONFLICT (...) DO UPDATE / DO NOTHING` |
| `sqlserver` | `mssql` | `[id]` | `@p1` | `2000` | `MERGE INTO ... USING (VALUES ...)` |

## Configuration

See [go-dcp configuration](https://github.com/Trendyol/go-dcp#configuration) for DCP settings. YAML files support `${ENV_VAR}` expansion. Checkpointing uses `go-dcp`'s default `checkpoint.type: "auto"` (`checkpoint.interval: 60s`) gated on `batch.Ack()`; set `checkpoint.type: "manual"` to commit synchronously after every flushed batch. Unset `dcp.config.priority` defaults to `"high"`.

### SQL (`sql.*`)

| Key | Type | Default | Description |
|:---|:---|:---|:---|
| `driverName` | string | *(required\*)* | Registered `database/sql` driver name (\*optional with `SetDB`). |
| `dialect` | string | inferred | Override dialect: `postgres`, `mysql`, `sqlite`, `sqlserver`. |
| `dsn` | string | | Explicit DSN (replaces host/port/user/password/dbName/sslMode; redacted in logs). |
| `host` / `port` | string / uint16 | *(required\*)* | DB host and port (\*optional with `dsn`, `SetDB`, or `sqlite`). |
| `user` / `password` | string | | DB credentials (`password` redacted in logs). |
| `dbName` | string | *(required\*)* | Database name or SQLite path / `:memory:` (\*optional with `dsn` or `SetDB`). |
| `sslMode` | string | `disable` | TLS/SSL mode for generated DSNs. |
| `batchSizeLimit` | int | `1000` | Max SQL actions per flush (`1..100,000`). |
| `batchByteSizeLimit` | int / string | `10mb` | Max estimated bytes per batch (max `1 GiB`). |
| `batchTickerDuration` | duration | `1s` | Max wait before flushing a partial batch. |
| `concurrentRequest` | int | `4` | Max in-flight SQL flushes (`1..256`; `1` = synchronous). |
| `useTransactions` | *bool | `false` | Wrap multi-statement batches in a transaction. |
| `maxParamsPerQuery` | int | dialect | Bind-parameter ceiling per coalesced statement. |
| `skipRowsAffected` | bool | `false` | Skip `Result.RowsAffected()` calls. |
| `pingOnStart` | *bool | `true` | Ping database during startup. |
| `connectTimeout` / `queryTimeout` | duration | `10s` / `30s` | Connect/ping timeout and per-batch execution timeout. |
| `maxOpenConns` / `maxIdleConns` | int | `max(c*2,16)` / `min(max(c,8),open)` | `sql.DB` connection pool limits. |
| `connMaxLifetime` / `connMaxIdleTime` | duration | `30m` / `5m` | `sql.DB` connection lifetime and idle TTL. |
| `retry.enabled` | bool | `false` | Retry transient SQL errors with full-jitter backoff. |
| `retry.maxRetries` | int | `3` | Max retry attempts when enabled (`0..20`). |
| `retry.initialInterval` / `maxInterval` | duration | `100ms` / `5s` | Retry backoff bounds when enabled. |
| `collectionTableMapping` | []object | *(required for DefaultMapper)* | Per-collection mappings (`collection` or `scope.collection`, `tableName`, `keyColumnName`, `valueColumnName`, optional `audit.{enabled,createdAtColumnName,updatedAtColumnName}`). |

## Metrics

All `go-dcp` metrics ([reference](https://github.com/Trendyol/go-dcp#exposed-metrics)) and `prometheus.DefaultGatherer` are exposed automatically on `/metrics` alongside 26 SQL-specific metrics (`cbgo_sql_connector_*`):

<details>
<summary>Show all 26 connector metrics</summary>

| Metric | Type | Labels | Description |
|:---|:---|:---|:---|
| `cbgo_sql_connector_latency_ms_current` | Gauge | — | Latest event-to-commit latency (ms). |
| `cbgo_sql_connector_latency_seconds` | Histogram | — | Event-to-commit latency (s). |
| `cbgo_sql_connector_bulk_request_process_latency_ms_current` | Gauge | — | Latest bulk flush duration (ms). |
| `cbgo_sql_connector_bulk_request_duration_seconds` | Histogram | — | Bulk flush duration (s). |
| `cbgo_sql_connector_mapper_duration_seconds` | Histogram | — | Micro-batch mapper duration (s). |
| `cbgo_sql_connector_batch_size_current` | Gauge | — | Actions in the latest batch flush. |
| `cbgo_sql_connector_batch_byte_size_current` | Gauge | — | Estimated bytes in the latest batch flush. |
| `cbgo_sql_connector_batch_in_flight_current` | Gauge | — | In-flight bulk flushes. |
| `cbgo_sql_connector_pipeline_pending_acks_current` | Gauge | — | Pending FIFO ack queue depth. |
| `cbgo_sql_connector_last_flush_timestamp_seconds` | Gauge | — | Unix timestamp of latest successful flush. |
| `cbgo_sql_connector_db_open_connections_current` | Gauge | — | Open `sql.DB` pool connections. |
| `cbgo_sql_connector_db_in_use_connections_current` | Gauge | — | Active `sql.DB` pool connections. |
| `cbgo_sql_connector_db_idle_connections_current` | Gauge | — | Idle `sql.DB` pool connections. |
| `cbgo_sql_connector_db_wait_count_total` | Counter | — | Total `sql.DB` pool connection waits. |
| `cbgo_sql_connector_db_wait_duration_seconds_total` | Counter | — | Cumulative `sql.DB` pool wait time (s). |
| `cbgo_sql_connector_bulk_request_total` | Counter | `result` | Completed bulk requests (`success`, `error`). |
| `cbgo_sql_connector_batch_flush_total` | Counter | `reason` | Flushes by trigger (`size`, `bytes`, `batch_end`, `ticker`, `shutdown`). |
| `cbgo_sql_connector_bulk_retry_total` | Counter | `reason` | Retries (`deadlock`, `serialization`, `lock_timeout`, `connection`, `timeout`). |
| `cbgo_sql_connector_sql_statement_total` | Counter | `kind` | Executed post-coalescing statements (`insert`, `upsert`, `update`, `delete`, `raw`, `custom`). |
| `cbgo_sql_connector_rows_affected_total` | Counter | — | Total rows reported affected. |
| `cbgo_sql_connector_exec_error_total` | Counter | `reason` | Failed executions (`deadlock`, `serialization`, `lock_timeout`, `connection`, `constraint`, `timeout`, `canceled`, `syntax`, `other`). |
| `cbgo_sql_connector_fallback_isolation_total` | Counter | — | Multi-row fallbacks to per-row execution. |
| `cbgo_sql_connector_event_skipped_total` | Counter | — | Events discarded by mapper or unknown kind. |
| `cbgo_sql_connector_pipeline_slot_wait_total` | Counter | — | Pipeline waits for a free flush slot. |
| `cbgo_sql_connector_pipeline_key_conflict_wait_total` | Counter | — | Pipeline waits on an ordering key conflict. |
| `cbgo_sql_connector_action_total` | Counter | `result`, `kind`, `table` | Processed actions (max 1000 label combinations, `__other__` overflow). |

</details>

## Development

```bash
make test              # Unit tests with -race
make lint              # golangci-lint v2.15.0 (root + test/integration)
make build-examples    # Build example modules
make compose           # Start Couchbase 8.0.4 + PostgreSQL 17
make test-integration  # Live E2E tests with -race
make compose-down      # Stop and remove containers/volumes
```

## Security · Contributing · License

See [SECURITY.md](SECURITY.md) and [CONTRIBUTING.md](CONTRIBUTING.md). Released under the MIT License.
