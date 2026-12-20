// Package remotelog implements todo.Log over a server that speaks the
// remote protocol (docs/design/remote-protocol.md).
//
// Confirmed transactions are kept in a local mirror, an ordinary store.Log
// whose events carry the server's seq as their tx. Every process on the
// machine shares the mirror under its file lock, so a CLI call downloads
// only what no process has fetched yet. The mirror only ever holds
// transactions the server has confirmed, in order, so it is a cache and safe
// to delete.
//
// Writes are optimistic: Update sends the events with the version of each
// touched item as this process last saw it. If another client got there
// first, the server answers with the transactions this process missed and fn
// runs again on them; the Service then recomputes, exactly as it does when
// another local process wins the file lock. Optimistic is about conflicts,
// not waiting: Update returns only once the server has answered.
package remotelog

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/todo"
)

// Timeout bounds one round trip of a write, and the catch-up at open.
const Timeout = 5 * time.Second

// pageSize is how many transactions one read asks for.
const pageSize = 500

// maxRounds bounds how often one Update goes round a conflict before
// giving up (fn normally ends it at once by returning errRetry).
const maxRounds = 5

// ErrOffline means the server can't be reached. The context stays readable
// from the mirror.
var ErrOffline = errors.New("offline")

// ErrSignIn means the server refused the token.
var ErrSignIn = errors.New("sign-in needed")

// OfflineError says which server can't be reached, and why.
type OfflineError struct {
	Server string
	Err    error
}

func (e *OfflineError) Error() string {
	return fmt.Sprintf("can't reach %s: read-only until it's back (%v)", e.Server, e.Err)
}

func (e *OfflineError) Unwrap() []error { return []error{ErrOffline, e.Err} }

// SignInError says which server refused the token.
type SignInError struct {
	Server string
	Err    error
}

func (e *SignInError) Error() string {
	return fmt.Sprintf("sign-in needed for %s (%v): run `todotil login %s`", e.Server, e.Err, e.Server)
}

func (e *SignInError) Unwrap() []error { return []error{ErrSignIn, e.Err} }

// Options configure Open.
type Options struct {
	// Client talks to the server; its API and Token must be set.
	Client *remote.Client
	// Context is the server's ID for the context.
	Context string
	// Mirror is the directory of the local mirror.
	Mirror string
	// Server names the server in messages (default: the API's host).
	Server string
	// Timeout overrides Timeout.
	Timeout time.Duration
	// Lenient opens from the mirror when the server refuses the token or
	// the context (other than for a newer format), as it does when the
	// server can't be reached, rather than failing. Status reports why.
	// The TUI uses it so the app always starts.
	Lenient bool
}

// Status is the connection as last seen.
type Status struct {
	Online bool
	// Err is why the last request failed, when not Online.
	Err error
	// Since is when Online last changed.
	Since time.Time
	// Checked is when the server was last tried.
	Checked time.Time
	// Head is the newest transaction this process has seen.
	Head uint64
}

// Log is a todo.Log backed by a server.
type Log struct {
	client  *remote.Client
	id      string
	server  string
	timeout time.Duration
	mirror  *store.Log
	// slowRetry is Run's pause after a failure that waiting won't fix (see
	// signInRetry).
	slowRetry time.Duration

	// mu serialises use of the mirror and of the fields below, between
	// Update and the background reader.
	mu       sync.Mutex
	head     uint64
	versions map[string]uint64
	own      map[uint64]bool // seqs this process wrote

	// pmu guards pending and status, so Poll never waits for a round trip.
	pmu     sync.Mutex
	pending []todo.Event
	status  Status
}

// Open loads the mirror, then fetches what is new on the server. If the
// server can't be reached, the log still opens, offline, from the mirror;
// Status says so and writes fail with an *OfflineError. A refused token or a
// context in a newer format fails Open, unless o.Lenient.
func Open(ctx context.Context, o Options) (*Log, []todo.Event, error) {
	l, events, err := open(ctx, o, false)
	if errors.Is(err, errMirrorAhead) {
		// The server has fewer transactions than the mirror, say after a
		// restore from backup. The server is the truth and the mirror only
		// a cache, so start the mirror again.
		l, events, err = open(ctx, o, true)
	}
	return l, events, err
}

func open(ctx context.Context, o Options, fresh bool) (*Log, []todo.Event, error) {
	if err := claimMirror(o.Mirror, o.Client.API, o.Context, fresh); err != nil {
		return nil, nil, err
	}
	mirror, loaded, err := store.Open(o.Mirror)
	if err != nil {
		return nil, nil, err
	}
	l := &Log{
		client: o.Client, id: o.Context, server: o.Server, timeout: o.Timeout, mirror: mirror,
		versions: map[string]uint64{}, own: map[uint64]bool{}, slowRetry: signInRetry,
	}
	if l.server == "" {
		if u, err := url.Parse(o.Client.API); err == nil {
			l.server = u.Host
		}
	}
	if l.timeout <= 0 {
		l.timeout = Timeout
	}
	for _, e := range loaded.Events {
		l.note(e)
	}
	events := loaded.Events
	l.mu.Lock()
	defer l.mu.Unlock()
	fetched, err := l.catchUpLocked(ctx)
	events = append(events, fetched...)
	switch {
	case err == nil:
		l.setStatus(nil, l.head)
	case errors.Is(err, ErrOffline), o.Lenient && refused(err):
		l.setStatus(err, l.head)
	default:
		_ = mirror.Close()
		return nil, nil, err
	}
	return l, events, nil
}

// errMirrorAhead means the server's head is behind the mirror's.
var errMirrorAhead = errors.New("the mirror is ahead of the server")

// refused reports whether err is the server refusing the token or the
// context, other than for a newer format, which must never be read.
func refused(err error) bool {
	var re *remote.Error
	return errors.Is(err, ErrSignIn) || (errors.As(err, &re) && re.Code != remote.CodeClientTooOld)
}

// Close releases the mirror. A running Run must be stopped first.
func (l *Log) Close() error { return l.mirror.Close() }

// Mirror is the local mirror, for backups and exports.
func (l *Log) Mirror() *store.Log { return l.mirror }

// Status reports the connection as last seen.
func (l *Log) Status() Status {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	return l.status
}

// setStatus records the outcome of a request. head is l.head, read by a
// caller holding mu (setStatus holds only pmu).
func (l *Log) setStatus(err error, head uint64) {
	l.pmu.Lock()
	defer l.pmu.Unlock()
	online := err == nil
	now := time.Now()
	if online != l.status.Online || l.status.Since.IsZero() {
		l.status.Since = now
	}
	l.status.Checked = now
	l.status.Online, l.status.Err = online, err
	l.status.Head = head
}

// note records an event's effect on item versions. Callers hold mu, or own
// l exclusively.
func (l *Log) note(e todo.Event) {
	l.head = max(l.head, e.Tx)
	switch e.Op {
	case todo.OpPut:
		if e.Item != nil {
			l.versions[e.Item.ID] = e.Tx
		}
	case todo.OpDel:
		l.versions[e.ID] = e.Tx
	}
}

// Poll returns events that arrived since the last call: what Run fetched,
// and what other processes on this machine put in the mirror. It never
// waits for the network. While an Update is in flight it skips the mirror
// until next time.
func (l *Log) Poll() ([]todo.Event, error) {
	var err error
	if l.mu.TryLock() {
		var f []todo.Event
		f, err = l.addLocked(nil)
		l.mu.Unlock()
		l.queue(f)
	}
	l.pmu.Lock()
	defer l.pmu.Unlock()
	out := l.pending
	l.pending = nil
	return out, err
}

func (l *Log) queue(events []todo.Event) {
	if len(events) == 0 {
		return
	}
	l.pmu.Lock()
	defer l.pmu.Unlock()
	l.pending = append(l.pending, events...)
}

// Update sends the events fn returns as one transaction. fn first gets every
// event this process hasn't seen, and again with the missed transactions
// when the server reports a conflict.
func (l *Log) Update(fn func(foreign []todo.Event) ([]todo.Event, error)) error {
	st := l.Status()
	if !st.Online && errors.Is(st.Err, ErrOffline) && time.Since(st.Checked) < l.timeout {
		// Just failed (Run keeps trying in the background): don't make
		// every keypress wait out a timeout.
		return st.Err
	}
	if !st.Online && errors.Is(st.Err, errMirrorAhead) {
		// The board holds transactions the server lost (a restore from
		// backup): writing on top of it could bring back what it lost.
		return st.Err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	foreign, err := l.addLocked(nil)
	if err != nil {
		return err
	}
	l.pmu.Lock()
	foreign = append(l.pending, foreign...)
	l.pending = nil
	l.pmu.Unlock()

	for range maxRounds {
		events, err := fn(foreign)
		if err != nil || len(events) == 0 {
			return err
		}
		wire, err := remote.NewEvents(events)
		if err != nil {
			return err
		}
		ids := remote.TouchedIDs(wire)
		base := make(map[string]uint64, len(ids))
		for _, id := range ids {
			base[id] = l.versions[id]
		}
		res, err := l.send(remote.Append{Key: newKey(), After: l.head, Base: base, Events: wire})
		var ce *remote.ConflictError
		switch {
		case err == nil:
			l.committed(res.Seq, events, ids)
			l.setStatus(nil, l.head)
			return nil
		case errors.As(err, &ce):
			l.setStatus(nil, l.head)
			before := l.head
			if foreign, err = l.addLocked(ce.Page.Txs); err != nil {
				return err
			}
			if l.head == before {
				return fmt.Errorf("%s reported a conflict but sent nothing new", l.server)
			}
		default:
			err = l.classify(err)
			if errors.Is(err, ErrOffline) || errors.Is(err, ErrSignIn) {
				l.setStatus(err, l.head)
			}
			return err
		}
	}
	return todo.ErrConflict
}

// send appends with the write timeout. A request that may or may not have
// arrived is sent once more with the same key, which the server answers
// with the original result.
func (l *Log) send(a remote.Append) (remote.Appended, error) {
	var (
		res remote.Appended
		err error
	)
	for attempt := range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
		res, err = l.client.Append(ctx, l.id, a)
		cancel()
		if err == nil || !transient(err) || attempt == 1 {
			break
		}
	}
	return res, err
}

// committed records a write the server accepted as seq, then brings the
// mirror up to it. Callers hold mu.
func (l *Log) committed(seq uint64, events []todo.Event, ids []string) {
	l.own[seq] = true
	for _, id := range ids {
		l.versions[id] = seq
	}
	var txs []remote.Tx
	if seq == l.head+1 {
		// Nobody wrote in between: the mirror can take it straight away.
		stamped := make([]todo.Event, len(events))
		for i, e := range events {
			e.Tx = seq
			stamped[i] = e
		}
		wire, err := remote.NewEvents(stamped)
		if err == nil {
			txs = []remote.Tx{{Seq: seq, Events: wire}}
		}
	} else {
		// Fetch what came in between (and our own write after it). If
		// that fails, Run or the next Update catches up later.
		ctx, cancel := context.WithTimeout(context.Background(), l.timeout)
		page, err := l.client.Read(ctx, l.id, l.head, int(min(seq-l.head, pageSize)), 0)
		cancel()
		if err == nil {
			txs = page.Txs
		}
	}
	if f, err := l.addLocked(txs); err == nil {
		l.queue(f)
	}
}

// catchUpLocked fetches every transaction after head into the mirror and
// returns the events this process hadn't seen.
func (l *Log) catchUpLocked(ctx context.Context) ([]todo.Event, error) {
	var out []todo.Event
	for {
		rctx, cancel := context.WithTimeout(ctx, l.timeout)
		page, err := l.client.Read(rctx, l.id, l.head, pageSize, 0)
		cancel()
		if err != nil {
			return out, l.classify(err)
		}
		if page.Head < l.head {
			return out, fmt.Errorf("%s has %d transactions and this machine's copy %d: %w", l.server, page.Head, l.head, errMirrorAhead)
		}
		f, err := l.addLocked(page.Txs)
		out = append(out, f...)
		if err != nil || !page.More {
			return out, err
		}
	}
}

// addLocked appends txs to the mirror, after picking up whatever other
// processes appended there first. It returns the events this process hasn't
// seen: the other processes' and the new txs', its own writes left out.
// Txs at or below the head are skipped, and it stops at a gap, so the mirror
// stays complete and in order. Callers hold mu.
func (l *Log) addLocked(txs []remote.Tx) ([]todo.Event, error) {
	var (
		unseen []todo.Event
		added  []todo.Event
		head   uint64
	)
	err := l.mirror.Update(func(foreign []todo.Event) ([]todo.Event, error) {
		unseen, added = unseen[:0], added[:0]
		for _, e := range foreign {
			l.note(e)
			if !l.own[e.Tx] {
				unseen = append(unseen, e)
			}
		}
		head = l.head
		for _, tx := range txs {
			if tx.Seq <= head {
				continue
			}
			if tx.Seq != head+1 {
				break
			}
			for _, re := range tx.Events {
				e, err := re.Decode()
				if err != nil {
					return nil, fmt.Errorf("%s: transaction %d: %w", l.server, tx.Seq, err)
				}
				e.Tx = tx.Seq
				added = append(added, e)
			}
			head = tx.Seq
		}
		return added, nil
	})
	if err != nil {
		return unseen, err
	}
	for _, e := range added {
		l.note(e)
		if !l.own[e.Tx] {
			unseen = append(unseen, e)
		}
	}
	return unseen, nil
}

// longPoll is how long Run asks the server to hold a read open.
const longPoll = 25 * time.Second

// signInRetry is how long Run waits after a refused sign-in or a mirror
// ahead of the server before asking again.
const signInRetry = time.Minute

// Run reads new transactions in the background until ctx ends, with long
// polls, so Poll has them ready. While the server can't be reached it
// retries with a growing pause.
func (l *Log) Run(ctx context.Context) {
	pause := time.Second
	for ctx.Err() == nil {
		l.mu.Lock()
		after := l.head
		l.mu.Unlock()
		// A deadline, so a connection that died without a reset (a laptop
		// that slept) can't hold the reader for as long as TCP takes to
		// notice.
		rctx, cancel := context.WithTimeout(ctx, longPoll+l.timeout)
		page, err := l.client.Read(rctx, l.id, after, pageSize, longPoll)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil && page.Head < after {
			err = fmt.Errorf("%s has %d transactions and this machine's copy %d: reopen the context (%w)", l.server, page.Head, after, errMirrorAhead)
		}
		if err != nil {
			err = l.classify(err)
			l.setStatus(err, after)
			wait := pause
			if errors.Is(err, ErrSignIn) || errors.Is(err, errMirrorAhead) {
				// Retrying soon can't help: the token was read at open
				// and the mirror needs a reopen. A refused token would
				// also count against the server's limit on failed
				// sign-ins, which other clients behind the same proxy
				// share.
				wait = l.slowRetry
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			pause = min(2*pause, 5*time.Second)
			continue
		}
		pause = time.Second
		l.mu.Lock()
		f, err := l.addLocked(page.Txs)
		head := l.head
		l.mu.Unlock()
		l.queue(f)
		l.setStatus(err, head)
	}
}

func (l *Log) classify(err error) error { return Classify(l.server, err) }

// Classify turns an error from a remote.Client into an *OfflineError, a
// *SignInError or a plain error, naming server in the message.
func Classify(server string, err error) error {
	var re *remote.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &re) && re.Status == http.StatusUnauthorized:
		return &SignInError{Server: server, Err: err}
	case errors.As(err, &re) && re.Code == remote.CodeClientTooOld:
		return fmt.Errorf("%s: this context is in a newer data format: upgrade todotil (%w)", server, err)
	case transient(err):
		return &OfflineError{Server: server, Err: err}
	}
	return err
}

// transient reports whether err means the server couldn't be reached or
// couldn't answer, rather than refusing the request.
func transient(err error) bool {
	var (
		re *remote.Error
		ne net.Error
		ue *url.Error
	)
	if errors.As(err, &re) {
		return re.Status == http.StatusBadGateway || re.Status == http.StatusServiceUnavailable ||
			re.Status == http.StatusGatewayTimeout || re.Code == remote.CodeUnavailable
	}
	return errors.As(err, &ne) || errors.As(err, &ue) || errors.Is(err, context.DeadlineExceeded)
}

func newKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
