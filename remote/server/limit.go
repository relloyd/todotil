package server

import (
	"net"
	"net/http"
	"sync"
	"time"
)

// Failed sign-ins per client: a burst of failBurst, then one more every
// failRefill. Tokens are too long to guess, so this is about keeping a
// misconfigured or hostile client from filling logs and burning CPU, not
// about guessing.
const (
	failBurst  = 20
	failRefill = 3 * time.Second
)

// failures limits failed authentication per client.
type failures struct {
	mu      sync.Mutex
	clients map[string]*bucket
	swept   time.Time
}

type bucket struct {
	used int       // failures not yet refilled
	at   time.Time // when used was last brought up to date
}

// refill brings b up to date at now.
func (b *bucket) refill(now time.Time) {
	n := int(now.Sub(b.at) / failRefill)
	if n <= 0 {
		return
	}
	b.used = max(0, b.used-n)
	b.at = b.at.Add(time.Duration(n) * failRefill)
}

// wait is how long the client must wait before it may try again, or 0.
func (f *failures) wait(client string, now time.Time) time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	b := f.clients[client]
	if b == nil {
		return 0
	}
	b.refill(now)
	if b.used < failBurst {
		return 0
	}
	return b.at.Add(failRefill).Sub(now)
}

// fail records a failed attempt.
func (f *failures) fail(client string, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clients == nil {
		f.clients = map[string]*bucket{}
	}
	if now.Sub(f.swept) > time.Minute {
		f.swept = now
		for k, b := range f.clients {
			if b.refill(now); b.used == 0 {
				delete(f.clients, k)
			}
		}
	}
	b := f.clients[client]
	if b == nil {
		b = &bucket{at: now}
		f.clients[client] = b
	}
	b.refill(now)
	if b.used == 0 {
		b.at = now
	}
	b.used++
}

// remoteHost is the default Config.ClientIP: the connection's address.
func remoteHost(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}
