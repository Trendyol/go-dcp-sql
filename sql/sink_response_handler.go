package sql

import (
	"context"
	rawSql "database/sql"

	"github.com/Trendyol/go-dcp-sql/config"
)

// SinkResponseHandlerInitContext supplies cloned SQL config and the shared DB pool
// once during connector initialization.
type SinkResponseHandlerInitContext struct {
	DB     *rawSql.DB
	Config config.SQL
}

// SinkResponseHandlerContext describes the outcome of executing a single SQL model.
type SinkResponseHandlerContext struct {
	Context      context.Context
	Model        Model
	ExecArgs     *ExecArgs
	Err          error
	RowsAffected int64
}

// SinkResponseHandler receives per-action execution outcomes. When configured,
// a failed multi-row batch rolls back and falls back to executing individual
// actions so valid rows commit and only offending rows trigger OnError.
// If OnError panics (for example when DLQ persistence fails), the batch is not
// acknowledged and DCP replays from the last committed checkpoint.
type SinkResponseHandler interface {
	OnInit(ctx *SinkResponseHandlerInitContext)
	OnSuccess(ctx *SinkResponseHandlerContext)
	OnError(ctx *SinkResponseHandlerContext)
}
