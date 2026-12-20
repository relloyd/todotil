// Package server implements todotil's remote protocol as an http.Handler.
// The protocol's rules (preconditions, idempotent resends, format checks,
// long polls, snapshots) live here; storage and sign-in plug in through
// Store, Auth and, optionally, DeviceFlow. todotil's reference server is
// one such store; a server with accounts and a database is another.
package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/relloyd/todotil/remote"
)

// Errors a Store or Auth returns.
var (
	// ErrUnauthenticated: the token is unknown, expired or revoked.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrNotFound: no such context, or not one the principal can see.
	ErrNotFound = errors.New("not found")
	// ErrForbidden: the principal can see it but not do this.
	ErrForbidden = errors.New("forbidden")
)

// Principal is who a request acts for.
type Principal struct {
	User      remote.User
	Device    remote.Device
	Scopes    []string
	ExpiresAt *time.Time
}

// Can reports whether the principal's token carries scope.
func (p Principal) Can(scope string) bool { return slices.Contains(p.Scopes, scope) }

// Auth checks bearer tokens.
type Auth interface {
	// Authenticate returns the token's principal, or ErrUnauthenticated.
	Authenticate(ctx context.Context, token string) (Principal, error)
	// Revoke ends a token (sign-out).
	Revoke(ctx context.Context, token string) error
}

// DeviceFlow issues tokens through RFC 8628 device sign-in. Approval happens
// on the server's own web pages, so it is outside this package.
type DeviceFlow interface {
	Start(ctx context.Context, clientName string) (remote.DeviceCode, error)
	// Token returns the token once the device is approved, and until then
	// an *remote.OAuthError (pending, slow down, denied or expired).
	Token(ctx context.Context, deviceCode string) (remote.Token, error)
}

// Stored is a transaction as a Store keeps it.
type Stored struct {
	remote.Tx
	// Hash identifies the request (base and events), to tell a resend
	// from a reused key.
	Hash string `json:"hash"`
}

// State is a context's state inside one atomic append.
type State interface {
	// Head is the newest seq, or 0.
	Head() uint64
	// Format is the highest data format written to the context, or 0.
	Format() int
	// Version is the seq of the transaction that last put or deleted the
	// item, or 0 if it never existed.
	Version(itemID string) (uint64, error)
	// ByKey returns the transaction written with key, or nil.
	ByKey(key string) (*Stored, error)
}

// Store keeps contexts and their transactions.
type Store interface {
	// Contexts lists those the principal can see, archived ones excluded.
	Contexts(ctx context.Context, p Principal) ([]remote.Context, error)
	// Context returns one, with the principal's role, or ErrNotFound.
	Context(ctx context.Context, p Principal, id string) (remote.Context, error)
	// CreateContext makes a context with the principal as owner. id is a
	// suggestion the store may change, for example to keep it unique.
	CreateContext(ctx context.Context, p Principal, id, name string) (remote.Context, error)
	RenameContext(ctx context.Context, p Principal, id, name string) (remote.Context, error)
	ArchiveContext(ctx context.Context, p Principal, id string) error

	// Read returns up to limit transactions after seq after, in order, and
	// the head.
	Read(ctx context.Context, id string, after uint64, limit int) ([]remote.Tx, uint64, error)
	// Append calls decide with the context's state, atomically with
	// storing what it returns: nothing when tx is nil. A returned tx has
	// Seq == Head()+1; storing it sets the version of every item its
	// events put or delete to Seq, and raises the context's format to
	// format if that is higher. An error from decide is returned as is.
	Append(ctx context.Context, id string, decide func(State) (tx *Stored, format int, err error)) error
}
