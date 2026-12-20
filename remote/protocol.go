// Package remote holds todotil's remote protocol: the wire types, a typed
// HTTP client and (in remote/server) a handler that implements the protocol
// on top of pluggable storage and authentication.
//
// The protocol is described in docs/design/remote-protocol.md. Like the todo
// package, it makes no compatibility promise in Go before todotil 1.0; the
// wire format is versioned by Protocol.
package remote

import (
	"encoding/json"
	"fmt"
	"time"
)

// Protocol is the protocol version this package speaks.
const Protocol = 1

// Headers sent with every request.
const (
	HeaderProtocol    = "Todotil-Protocol"
	HeaderFormat      = "Todotil-Format"
	HeaderIdempotency = "Idempotency-Key"
)

// WellKnownPath is where discovery lives, on the host the user typed.
const WellKnownPath = "/.well-known/todotil"

// NDJSON is the media type for one JSON value per line.
const NDJSON = "application/x-ndjson"

// TokenPrefix starts every token, so secret scanners can spot them.
const TokenPrefix = "tdl_"

// Discovery is the answer at WellKnownPath.
type Discovery struct {
	Protocol []int    `json:"protocol"`
	API      string   `json:"api"`
	SignIn   *SignIn  `json:"sign_in,omitempty"`
	Formats  Formats  `json:"formats"`
	Limits   Limits   `json:"limits"`
	Features []string `json:"features"`
	Server   string   `json:"server,omitempty"`
}

// SignIn names the device-flow endpoints, when the server offers it.
type SignIn struct {
	DeviceAuthorization string `json:"device_authorization"`
	Token               string `json:"token"`
}

// Formats is the range of data formats a server accepts.
type Formats struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

// Limits bounds requests.
type Limits struct {
	TxBytes     int64 `json:"tx_bytes"`
	TxEvents    int   `json:"tx_events"`
	ImportBytes int64 `json:"import_bytes"`
	WaitSeconds int   `json:"wait_seconds"`
}

// DefaultLimits are the limits the protocol suggests.
func DefaultLimits() Limits {
	return Limits{TxBytes: 1 << 20, TxEvents: 1000, ImportBytes: 32 << 20, WaitSeconds: 30}
}

// Roles on a context.
const (
	RoleOwner  = "owner"
	RoleEditor = "editor"
	RoleViewer = "viewer"
)

// Scopes a token can carry.
const (
	ScopeRead  = "read"
	ScopeWrite = "write"
)

// Context is one board on a server.
type Context struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Format  int       `json:"format"`
	Head    uint64    `json:"head"`
	Role    string    `json:"role"`
	Created time.Time `json:"created"`
}

// CanWrite reports whether the role may append.
func (c Context) CanWrite() bool { return c.Role == RoleOwner || c.Role == RoleEditor }

// NewContext asks to create a context. ID is a suggestion.
type NewContext struct {
	Name string `json:"name"`
	ID   string `json:"id,omitempty"`
}

// ContextList is the answer to GET /contexts.
type ContextList struct {
	Contexts []Context `json:"contexts"`
}

// Tx is one stored transaction.
type Tx struct {
	Seq    uint64    `json:"seq"`
	Key    string    `json:"key"`
	At     time.Time `json:"at"`
	Device string    `json:"device,omitempty"`
	Events []Event   `json:"events"`
}

// TxPage is the answer to GET /contexts/{id}/tx.
type TxPage struct {
	Head uint64 `json:"head"`
	Txs  []Tx   `json:"txs"`
	More bool   `json:"more"`
}

// Append is the body of POST /contexts/{id}/tx.
type Append struct {
	Key    string            `json:"key"`
	After  uint64            `json:"after"`
	Base   map[string]uint64 `json:"base"`
	Events []Event           `json:"events"`
}

// Appended is the answer to a successful append.
type Appended struct {
	Seq       uint64    `json:"seq"`
	At        time.Time `json:"at"`
	Duplicate bool      `json:"duplicate,omitempty"`
}

// ConflictBody is the 409 answer to an append whose base has moved on.
type ConflictBody struct {
	ErrorBody
	Conflicts []string `json:"conflicts"`
	Head      uint64   `json:"head"`
	Txs       []Tx     `json:"txs"`
	More      bool     `json:"more"`
}

// Snapshot is the board as of Seq, built from the envelope fields alone.
type Snapshot struct {
	Seq    uint64         `json:"seq"`
	Format int            `json:"format"`
	Items  []SnapshotItem `json:"items"`
	Links  []Link         `json:"links"`
}

// SnapshotItem is one item at its latest version.
type SnapshotItem struct {
	Version uint64 `json:"version"`
	By      string `json:"by,omitempty"`
	// Item is the item's JSON as its client wrote it; see [Event].
	Item json.RawMessage `json:"item"`
}

// Link is a cached page title.
type Link struct {
	URL   string `json:"url"`
	Title string `json:"title"`
}

// SnapshotHeader is the first line of an NDJSON snapshot.
type SnapshotHeader struct {
	Seq    uint64 `json:"seq"`
	Format int    `json:"format"`
}

// SnapshotLine is any later line of an NDJSON snapshot: an item or a link.
type SnapshotLine struct {
	Version uint64          `json:"version,omitempty"`
	By      string          `json:"by,omitempty"`
	Item    json.RawMessage `json:"item,omitempty"`
	Link    *Link           `json:"link,omitempty"`
}

// Imported is the answer to POST /contexts/{id}/import.
type Imported struct {
	Seq    uint64 `json:"seq"`
	Items  int    `json:"items"`
	Events int    `json:"events"`
}

// WhoAmI is the answer to GET /whoami.
type WhoAmI struct {
	User      User       `json:"user"`
	Device    Device     `json:"device"`
	Scopes    []string   `json:"scopes"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// User is the account a token acts for.
type User struct {
	ID    string `json:"id"`
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// Device is the device a token was issued to.
type Device struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DeviceStart is the body of POST /device.
type DeviceStart struct {
	ClientName string `json:"client_name"`
}

// DeviceCode is the answer to POST /device (RFC 8628 §3.2).
type DeviceCode struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri"`
	VerificationURIComplete string `json:"verification_uri_complete,omitempty"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// DeviceTokenRequest is the body of POST /device/token.
type DeviceTokenRequest struct {
	DeviceCode string `json:"device_code"`
}

// Token is the answer once a device is approved.
type Token struct {
	AccessToken string     `json:"access_token"`
	TokenType   string     `json:"token_type"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Device      Device     `json:"device"`
	Scopes      []string   `json:"scopes"`
}

// OAuth device-flow errors (RFC 8628 §3.5), sent as {"error": "<code>"}.
const (
	OAuthPending  = "authorization_pending"
	OAuthSlowDown = "slow_down"
	OAuthDenied   = "access_denied"
	OAuthExpired  = "expired_token"
)

// OAuthError is a device-flow refusal.
type OAuthError struct {
	Code string `json:"error"`
}

func (e *OAuthError) Error() string { return "device sign-in: " + e.Code }

// Error codes.
const (
	CodeBadRequest      = "bad_request"
	CodeMissingBase     = "missing_base"
	CodeTooLarge        = "too_large"
	CodeUnauthenticated = "unauthenticated"
	CodeForbidden       = "forbidden"
	CodeNotFound        = "not_found"
	CodeConflict        = "conflict"
	CodeCompacted       = "compacted"
	CodeKeyReused       = "key_reused"
	CodeClientTooOld    = "client_too_old"
	CodeServerTooOld    = "server_too_old"
	CodeRateLimited     = "rate_limited"
	CodeUnavailable     = "unavailable"
	CodeInternal        = "internal"
)

// ErrorBody wraps an Error, as every non-2xx answer does.
type ErrorBody struct {
	Error Error `json:"error"`
}

// Error is a protocol error. Clients act on Code, never on Message.
type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	// RetryAfter is the server's Retry-After, for 429 and 503.
	RetryAfter time.Duration `json:"-"`
}

func (e *Error) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("%s (%d)", e.Code, e.Status)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// ConflictError is a 409 conflict with the transactions the client missed.
type ConflictError struct {
	Err       *Error
	Conflicts []string
	Page      TxPage
}

func (e *ConflictError) Error() string { return e.Err.Error() }

// Unwrap exposes the protocol error, so errors.As finds its code.
func (e *ConflictError) Unwrap() error { return e.Err }

// TouchedIDs returns the item IDs events put or delete: the ones a write's
// base must name.
func TouchedIDs(events []Event) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range events {
		id := e.ItemID
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
