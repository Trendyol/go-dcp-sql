package bulk

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	errReasonDeadlock      = "deadlock"
	errReasonSerialization = "serialization"
	errReasonLockTimeout   = "lock_timeout"
	errReasonConnection    = "connection"
	errReasonConstraint    = "constraint"
	errReasonTimeout       = "timeout"
	errReasonCanceled      = "canceled"
	errReasonSyntax        = "syntax"
	errReasonOther         = "other"
)

type sqlStateError interface {
	SQLState() string
}

func extractSQLState(err error) string {
	var stErr sqlStateError
	if errors.As(err, &stErr) {
		return strings.ToUpper(stErr.SQLState())
	}
	return ""
}

func classifySQLError(err error) (reason string, retryable bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, context.Canceled) {
		return errReasonCanceled, false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return errReasonTimeout, true
	}
	if errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EPIPE) {
		return errReasonConnection, true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return errReasonTimeout, true
		}
		return errReasonConnection, true
	}

	if code := extractSQLState(err); code != "" {
		if r, ok, retry := classifySQLState(code); ok {
			return r, retry
		}
	}

	return classifySQLErrorMessage(strings.ToLower(err.Error()))
}

func classifySQLErrorMessage(msg string) (reason string, retryable bool) {
	switch {
	case strings.Contains(msg, "deadlock"), strings.Contains(msg, "40p01"), strings.Contains(msg, "error 1213"):
		return errReasonDeadlock, true
	case strings.Contains(msg, "could not serialize access"), strings.Contains(msg, "40001"):
		return errReasonSerialization, true
	case strings.Contains(msg, "lock timeout"), strings.Contains(msg, "lock wait timeout"),
		strings.Contains(msg, "sqlite_busy"), strings.Contains(msg, "database is locked"),
		strings.Contains(msg, "error 1205"), strings.Contains(msg, "55p03"):
		return errReasonLockTimeout, true
	case strings.Contains(msg, "cannot connect now"), strings.Contains(msg, "connection refused"),
		strings.Contains(msg, "broken pipe"), strings.Contains(msg, "bad connection"),
		strings.Contains(msg, "server has gone away"), strings.Contains(msg, "too many connections"):
		return errReasonConnection, true
	case strings.Contains(msg, "duplicate key"), strings.Contains(msg, "unique constraint"),
		strings.Contains(msg, "foreign key constraint"), strings.Contains(msg, "not-null constraint"),
		strings.Contains(msg, "check constraint"), strings.Contains(msg, "duplicate entry"),
		strings.Contains(msg, "constraint failed"):
		return errReasonConstraint, false
	case strings.Contains(msg, "syntax error"), strings.Contains(msg, "undefined column"),
		strings.Contains(msg, "does not exist"):
		return errReasonSyntax, false
	default:
		return errReasonOther, false
	}
}

func classifySQLState(code string) (reason string, matched bool, retryable bool) {
	switch code {
	case "40P01":
		return errReasonDeadlock, true, true
	case "40001":
		return errReasonSerialization, true, true
	case "55P03":
		return errReasonLockTimeout, true, true
	case "57P01", "57P02", "57P03", "53300":
		return errReasonConnection, true, true
	}
	switch {
	case strings.HasPrefix(code, "08"):
		return errReasonConnection, true, true
	case strings.HasPrefix(code, "23"):
		return errReasonConstraint, true, false
	case strings.HasPrefix(code, "42"):
		return errReasonSyntax, true, false
	default:
		return "", false, false
	}
}

func retryBackoffDuration(attempt int, initial, maxDur time.Duration) time.Duration {
	if initial <= 0 {
		return 0
	}
	if maxDur < initial {
		maxDur = initial
	}
	backoff := initial
	for range attempt {
		if backoff >= maxDur/2 {
			backoff = maxDur
			break
		}
		backoff *= 2
	}
	if backoff <= 0 {
		return 0
	}
	// Full jitter in [backoff/2, backoff] prevents synchronized deadlock retries across workers.
	half := backoff / 2
	if half <= 0 {
		return backoff
	}
	//nolint:gosec // G404: non-cryptographic jitter for retry backoff
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
