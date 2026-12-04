package postgres

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// RetryTransient repeats a safe database operation until it succeeds, rejects, or is canceled.
func RetryTransient(ctx context.Context, attempt func() error, onRetry func(error, time.Duration)) error {
	for delay := time.Second; ; delay = min(delay*2, 30*time.Second) {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := attempt()
		if err == nil || !isTransientError(err) {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		onRetry(err, delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func isTransientError(err error) bool {
	var dbError *pgconn.PgError
	if errors.As(err, &dbError) {
		switch dbError.Code {
		case "08000", "08001", "08003", "08006", "08007", // Connection exceptions.
			"40001", "40P01", "55P03", // Transaction contention.
			"53300", "57P01", "57P02", "57P03": // Server capacity or availability.
			return true
		default:
			return false
		}
	}
	var networkError *net.OpError
	return pgconn.SafeToRetry(err) || pgconn.Timeout(err) || errors.As(err, &networkError) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}
