package store

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/airingursb/hum/internal/core"
)

// NotifierFunc adapts a function to core.Notifier.
type NotifierFunc func(eventID int64)

// Notify calls f.
func (f NotifierFunc) Notify(eventID int64) { f(eventID) }

// Notifiers fans one wake-up out to several notifiers (dispatcher, caches).
type Notifiers []core.Notifier

// Notify calls each notifier in order.
func (ns Notifiers) Notify(eventID int64) {
	for _, n := range ns {
		n.Notify(eventID)
	}
}

// Listener holds one connection that LISTENs on 'hum_events' and calls
// Notify with the event id of every committed outbox row, on every humd
// instance (8.4). After each (re)connect it calls Notify(0): notifications
// sent while it was disconnected are lost, so receivers must catch up from
// their own cursor, as the dispatcher does.
type Listener struct {
	connCfg  *pgx.ConnConfig
	notifier core.Notifier
	logger   *slog.Logger
	minWait  time.Duration
	maxWait  time.Duration
}

// ListenerOption configures NewListener.
type ListenerOption func(*Listener)

// WithListenerLogger logs reconnects.
func WithListenerLogger(l *slog.Logger) ListenerOption {
	return func(x *Listener) { x.logger = l }
}

// WithReconnectBackoff sets the wait between reconnect attempts, doubling
// from min to max (defaults 100 ms and 10 s).
func WithReconnectBackoff(min, max time.Duration) ListenerOption {
	return func(x *Listener) { x.minWait, x.maxWait = min, max }
}

// WithApplicationName sets the listener connection's application_name
// (default "humd-listener"), to find it in pg_stat_activity.
func WithApplicationName(name string) ListenerOption {
	return func(x *Listener) { x.connCfg.RuntimeParams["application_name"] = name }
}

// NewListener uses the pool's connection settings for its own dedicated
// connection, so it does not hold a pool slot.
func NewListener(pool *pgxpool.Pool, n core.Notifier, opts ...ListenerOption) *Listener {
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = "humd-listener"
	l := &Listener{
		connCfg:  cfg,
		notifier: n,
		minWait:  100 * time.Millisecond,
		maxWait:  10 * time.Second,
	}
	for _, o := range opts {
		o(l)
	}
	return l
}

// Run listens until ctx ends, reconnecting with backoff. It returns ctx's
// error.
func (l *Listener) Run(ctx context.Context) error {
	wait := l.minWait
	for {
		err := l.session(ctx, func() { wait = l.minWait })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if l.logger != nil {
			l.logger.Warn("hum_events listener disconnected", "err", err, "retry_in", wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait *= 2
		if wait > l.maxWait {
			wait = l.maxWait
		}
	}
}

// session connects, LISTENs and forwards notifications until the connection
// fails. connected is called once LISTEN is in place.
func (l *Listener) session(ctx context.Context, connected func()) error {
	conn, err := pgx.ConnectConfig(ctx, l.connCfg)
	if err != nil {
		return err
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(cctx)
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+EventsChannel); err != nil {
		return err
	}
	connected()
	l.notifier.Notify(0)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return err
		}
		if n.Channel != EventsChannel {
			continue
		}
		id, perr := strconv.ParseInt(n.Payload, 10, 64)
		if perr != nil || id < 0 {
			id = 0
		}
		l.notifier.Notify(id)
	}
}
