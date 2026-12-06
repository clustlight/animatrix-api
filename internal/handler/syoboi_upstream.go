package handler

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"time"
)

const syoboiRequestSchema = `
CREATE TABLE IF NOT EXISTS animatrix_syoboi_upstream (
    singleton boolean PRIMARY KEY CHECK (singleton),
    next_request_at timestamptz NOT NULL DEFAULT now(),
    backoff_status integer NOT NULL DEFAULT 0
);
INSERT INTO animatrix_syoboi_upstream (singleton) VALUES (true) ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS animatrix_syoboi_cache (
    url text PRIMARY KEY,
    body bytea NOT NULL,
    expires_at timestamptz NOT NULL
);`

const (
	syoboiRequestLock = 520247223
	syoboiQueueBudget = 2 * time.Second
)

func (h *syoboiHandler) request(ctx context.Context, operation, endpoint, accept string, before func(context.Context) error, decode func([]byte) ([]byte, error)) ([]byte, error) {
	started := time.Now()
	queue, stopWaiting := context.WithTimeout(ctx, syoboiQueueBudget)
	defer stopWaiting()
	if decode != nil {
		body, err := h.cachedResponse(queue, h.db, endpoint)
		if err != nil || body != nil {
			return body, syoboiQueueError(ctx, queue, operation, started, err)
		}
	}
	if err := h.acquireUpstream(queue); err != nil {
		return nil, syoboiQueueError(ctx, queue, operation, started, err)
	}
	defer h.releaseUpstream()

	next, code := h.nextRequest, h.backoffCode
	var tx *sql.Tx
	var finish context.Context
	if h.db != nil {
		// Keep the lock and persist the next allowed time even if the caller disconnects.
		var finishCancel context.CancelFunc
		finish, finishCancel = context.WithTimeout(context.WithoutCancel(ctx), 18*time.Second)
		defer finishCancel()
		var err error
		tx, err = h.db.BeginTx(finish, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(queue, "SELECT pg_advisory_xact_lock($1)", syoboiRequestLock); err != nil {
			return nil, syoboiQueueError(ctx, queue, operation, started, err)
		}
		if decode != nil {
			body, err := h.cachedResponse(queue, tx, endpoint)
			if err != nil || body != nil {
				return body, syoboiQueueError(ctx, queue, operation, started, err)
			}
		}
		var seconds float64
		if err := tx.QueryRowContext(queue, `
SELECT extract(epoch FROM next_request_at - clock_timestamp()), backoff_status
FROM animatrix_syoboi_upstream WHERE singleton`).Scan(&seconds, &code); err != nil {
			return nil, syoboiQueueError(ctx, queue, operation, started, err)
		}
		next = time.Now().Add(time.Duration(seconds * float64(time.Second)))
	} else if decode != nil {
		if body := h.cached(endpoint); body != nil {
			return body, nil
		}
	}

	if err := waitForSyoboi(queue, next, code); err != nil {
		return nil, syoboiQueueError(ctx, queue, operation, started, err)
	}
	if before != nil {
		if err := before(queue); err != nil {
			return nil, syoboiQueueError(ctx, queue, operation, started, err)
		}
	}
	stopWaiting()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sent := time.Now()
	body, headers, requestErr := h.get(ctx, endpoint, accept)
	duration := time.Since(sent)
	delay, code := syoboiRequestGap, 0
	status := http.StatusOK
	source := "upstream"
	if requestErr != nil {
		status = syoboiHTTPStatus(requestErr)
		var upstream *syoboiStatusError
		switch {
		case errors.As(requestErr, &upstream) && upstream.retryAfter > 0:
			delay, code = upstream.retryAfter, upstream.status
		case status == http.StatusGatewayTimeout || errors.Is(requestErr, context.Canceled):
			delay, code = 5*time.Second, http.StatusServiceUnavailable
		}
	}
	if requestErr == nil && decode != nil {
		body, requestErr = decode(body)
		if requestErr != nil {
			source = "response"
			status = syoboiHTTPStatus(requestErr)
		}
	}
	log.Printf("syoboi operation=%s source=%s status=%d queue=%s upstream=%s", operation, source, status, sent.Sub(started).Round(time.Millisecond), duration.Round(time.Millisecond))

	if tx != nil {
		if _, err := tx.ExecContext(finish, `
UPDATE animatrix_syoboi_upstream
SET next_request_at = clock_timestamp() + $1 * interval '1 second', backoff_status = $2
WHERE singleton`, delay.Seconds(), code); err != nil {
			return nil, err
		}
		if requestErr == nil && decode != nil {
			if err := storeSyoboiResponse(finish, tx, endpoint, body, syoboiCacheExpiry(headers)); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	} else {
		h.nextRequest, h.backoffCode = time.Now().Add(delay), code
		if requestErr == nil && decode != nil {
			h.remember(endpoint, body, syoboiCacheExpiry(headers))
		}
	}
	return body, requestErr
}

func syoboiQueueError(ctx, queue context.Context, operation string, started time.Time, err error) error {
	if err == nil {
		return nil
	}
	if queue.Err() != nil {
		err = queue.Err()
	}
	source := "queue"
	var upstream *syoboiStatusError
	switch {
	case errors.As(err, &upstream) && upstream.deferred:
		source = "shared_backoff"
	case errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil:
		err = &syoboiStatusError{status: http.StatusServiceUnavailable, retryAfter: syoboiQueueBudget, deferred: true}
	}
	if !errors.Is(err, context.Canceled) {
		log.Printf("syoboi operation=%s source=%s status=%d queue=%s upstream=0s", operation, source, syoboiHTTPStatus(err), time.Since(started).Round(time.Millisecond))
	}
	return err
}

func waitForSyoboi(ctx context.Context, next time.Time, status int) error {
	delay := time.Until(next)
	if delay <= 0 {
		return ctx.Err()
	}
	if status != 0 {
		return &syoboiStatusError{status: status, retryAfter: delay, deferred: true}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

type syoboiCacheReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (h *syoboiHandler) cachedResponse(ctx context.Context, db syoboiCacheReader, key string) ([]byte, error) {
	// Unit callers without a database still share the in-process cache.
	if h.db == nil {
		return h.cached(key), nil
	}
	var body []byte
	err := db.QueryRowContext(ctx,
		"SELECT body FROM animatrix_syoboi_cache WHERE url = $1 AND expires_at > clock_timestamp()", key).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return body, err
}

func storeSyoboiResponse(ctx context.Context, tx *sql.Tx, key string, body []byte, expiry time.Time) error {
	if len(body) > syoboiCacheBodyLimit || !time.Now().Before(expiry) {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO animatrix_syoboi_cache (url, body, expires_at) VALUES ($1, $2, $3)
ON CONFLICT (url) DO UPDATE SET body = EXCLUDED.body, expires_at = EXCLUDED.expires_at`, key, body, expiry); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
DELETE FROM animatrix_syoboi_cache WHERE expires_at <= clock_timestamp() OR url IN (
    SELECT url FROM animatrix_syoboi_cache ORDER BY expires_at DESC, url OFFSET $1
)`, syoboiCacheEntries)
	return err
}
