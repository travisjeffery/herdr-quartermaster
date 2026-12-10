package postgres

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// LISTEN/NOTIFY wake channels emitted by the qm_core triggers.
const (
	ChannelEvents = "qm_events"
	ChannelTicker = "qm_ticker"

	defaultListenRetryMin = 50 * time.Millisecond
	defaultListenRetryMax = 2 * time.Second
	listenReadyTimeout    = 5 * time.Second
	listenCloseTimeout    = 2 * time.Second
)

var pglistenChannelRE = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)

// Listener holds one dedicated (non-pooled) connection that runs LISTEN on a
// single channel and fans wakeups out to any number of in-process waiters.
//
// NOTIFY is fire-and-forget: a dropped connection or restarted process misses
// notifications. Listener therefore never carries data, only wakeups, and it
// wakes every subscriber both on each notification and on each connection
// state change (connect, disconnect, reconnect). Consumers follow the
// subscribe-then-catch-up loop:
//
//  1. ch, live := l.Subscribe(ctx)   // before reading
//  2. read durable rows after the last processed position
//  3. block on ch, a bounded safety-net timer, or ctx
//
// Because the subscription is taken before the catch-up read, any row
// committed after that read either produces a notification that closes ch, or
// the connection drops and the resulting state change closes ch. Either way
// the waiter re-reads; nothing committed is ever skipped.
type Listener struct {
	db       *DB
	channel  string
	retryMin time.Duration
	retryMax time.Duration

	startOnce sync.Once
	ready     chan struct{}
	readyOnce sync.Once
	cancel    context.CancelFunc
	done      chan struct{}

	mu         sync.Mutex
	wake       chan struct{}
	live       bool
	closed     bool
	pid        uint32
	notifies   uint64
	connects   uint64
	disconnect uint64
}

// ListenerStats is a point-in-time view of a Listener for health checks and tests.
type ListenerStats struct {
	Live          bool
	BackendPID    uint32
	Notifications uint64
	Connects      uint64
	Disconnects   uint64
}

// NewListener returns an idle Listener for channel. The dedicated connection is
// opened lazily on the first Subscribe and kept until Close.
func NewListener(db *DB, channel string) (*Listener, error) {
	if db == nil || db.poolCfg == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if !pglistenChannelRE.MatchString(channel) {
		return nil, fmt.Errorf("%w: invalid listen channel %q", store.ErrInvalidInput, channel)
	}
	return &Listener{
		db:       db,
		channel:  channel,
		retryMin: defaultListenRetryMin,
		retryMax: defaultListenRetryMax,
		ready:    make(chan struct{}),
		done:     make(chan struct{}),
		wake:     make(chan struct{}),
	}, nil
}

// Channel returns the LISTEN channel name.
func (l *Listener) Channel() string { return l.channel }

// Subscribe returns a channel that is closed on the next notification or
// connection state change, and whether the LISTEN session is live right now.
// Call it BEFORE the catch-up read. When live is false (connecting, between
// reconnects, or closed) the caller must fall back to a short bounded poll.
func (l *Listener) Subscribe(ctx context.Context) (<-chan struct{}, bool) {
	l.start()
	select {
	case <-l.ready:
	default:
		timer := time.NewTimer(listenReadyTimeout)
		defer timer.Stop()
		select {
		case <-l.ready:
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.wake, l.live && !l.closed
}

// Stats reports the listener's current connection state and counters.
func (l *Listener) Stats() ListenerStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return ListenerStats{
		Live:          l.live && !l.closed,
		BackendPID:    l.pid,
		Notifications: l.notifies,
		Connects:      l.connects,
		Disconnects:   l.disconnect,
	}
}

// Close stops the listener, closes its dedicated connection, and wakes every
// subscriber so none blocks on a channel that will never fire.
func (l *Listener) Close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	cancel := l.cancel
	l.mu.Unlock()
	if cancel != nil {
		cancel()
		<-l.done
	}
	l.markReady()
	l.mu.Lock()
	l.live = false
	l.pid = 0
	l.broadcastLocked()
	l.mu.Unlock()
}

func (l *Listener) start() {
	l.startOnce.Do(func() {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			l.markReady()
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		l.cancel = cancel
		l.mu.Unlock()
		go l.run(ctx)
	})
}

func (l *Listener) markReady() {
	l.readyOnce.Do(func() { close(l.ready) })
}

// broadcastLocked wakes every current subscriber. Callers hold l.mu.
func (l *Listener) broadcastLocked() {
	close(l.wake)
	l.wake = make(chan struct{})
}

func (l *Listener) setState(live bool, pid uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	changed := l.live != live || (live && l.pid != pid)
	if live {
		l.connects++
	} else if l.live {
		l.disconnect++
	}
	l.live = live
	l.pid = pid
	// Only an actual state transition wakes subscribers: a disconnect moves
	// waiters to DegradedPoll, and a reconnect triggers catch-up for any
	// notifications lost while down. Repeated failed reconnects keep
	// live=false and must not wake waiters or bypass DegradedPoll.
	if changed {
		l.broadcastLocked()
	}
}

func (l *Listener) run(ctx context.Context) {
	defer close(l.done)
	backoff := l.retryMin
	for ctx.Err() == nil {
		conn, err := l.connect(ctx)
		if err != nil {
			l.setState(false, 0)
			l.markReady()
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			backoff = min(backoff*2, l.retryMax)
			continue
		}
		backoff = l.retryMin
		l.setState(true, conn.PgConn().PID())
		l.markReady()
		for {
			if _, werr := conn.WaitForNotification(ctx); werr != nil {
				break
			}
			l.mu.Lock()
			l.notifies++
			l.broadcastLocked()
			l.mu.Unlock()
		}
		closeCtx, cancel := context.WithTimeout(context.Background(), listenCloseTimeout)
		_ = conn.Close(closeCtx)
		cancel()
		l.setState(false, 0)
	}
}

func (l *Listener) connect(ctx context.Context) (*pgx.Conn, error) {
	conn, err := l.db.DialDedicated(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{l.channel}.Sanitize()); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), listenCloseTimeout)
		_ = conn.Close(closeCtx)
		cancel()
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w: listen %s: %v", store.ErrUnavailable, l.channel, err)
	}
	return conn, nil
}
