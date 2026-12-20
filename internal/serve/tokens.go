package serve

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"github.com/relloyd/todotil/internal/config"
	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/remote/server"
)

// TokenFile authenticates bearer tokens listed in a file, one per line:
//
//	<sha256 of the token, hex> <scopes, comma-separated> <name>
//
// Only hashes are stored, so the file is no use to someone who reads it.
// The file is re-read when it changes, so tokens added or removed with
// `todotil serve token` take effect without a restart.
type TokenFile struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	fi      os.FileInfo // the file as last read; nil forces a re-read
	entries []tokenEntry
}

type tokenEntry struct {
	hash   [sha256.Size]byte
	scopes []string
	name   string
}

// OpenTokenFile reads path; a missing file has no tokens.
func OpenTokenFile(path string) (*TokenFile, error) {
	t := &TokenFile{path: path, now: time.Now}
	if err := t.reload(); err != nil {
		return nil, err
	}
	return t, nil
}

// reload re-reads the file if it changed. Callers hold t.mu, or own t.
func (t *TokenFile) reload() error {
	fi, err := os.Stat(t.path)
	if errors.Is(err, os.ErrNotExist) {
		t.entries, t.fi = nil, nil
		return nil
	}
	if err != nil {
		return err
	}
	if t.unchanged(fi) {
		return nil
	}
	// Windows reports 0666 for any writable file, so the mode says nothing
	// there.
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s: readable by others (mode %v): chmod 600 it", t.path, fi.Mode().Perm())
	}
	b, err := os.ReadFile(t.path)
	if err != nil {
		return err
	}
	entries, err := parseTokens(b)
	if err != nil {
		return fmt.Errorf("%s: %w", t.path, err)
	}
	t.entries, t.fi = entries, fi
	return nil
}

// mtimeTick is the coarsest mtime resolution we allow for (FAT has 2s).
const mtimeTick = 2 * time.Second

// unchanged reports whether fi is the file as last read. `token rm` and
// `token new` can give a file of the same size within one mtime tick, so
// the file must also be the same one (WriteFileAtomic renames a new file
// into place), and a file modified within the last tick is always
// re-read: a second write in that tick wouldn't change its mtime.
func (t *TokenFile) unchanged(fi os.FileInfo) bool {
	return t.fi != nil && t.entries != nil && os.SameFile(fi, t.fi) &&
		fi.ModTime().Equal(t.fi.ModTime()) && fi.Size() == t.fi.Size() &&
		t.now().Sub(fi.ModTime()) > mtimeTick
}

func parseTokens(b []byte) ([]tokenEntry, error) {
	entries := []tokenEntry{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 {
			return nil, fmt.Errorf("line %d: want <hash> <scopes> <name>", n)
		}
		h, err := hex.DecodeString(f[0])
		if err != nil || len(h) != sha256.Size {
			return nil, fmt.Errorf("line %d: bad hash", n)
		}
		e := tokenEntry{scopes: strings.Split(f[1], ","), name: f[2]}
		copy(e.hash[:], h)
		entries = append(entries, e)
	}
	return entries, sc.Err()
}

func hashToken(tok string) [sha256.Size]byte { return sha256.Sum256([]byte(tok)) }

// Authenticate finds the token's entry, comparing every hash in constant time.
func (t *TokenFile) Authenticate(_ context.Context, tok string) (server.Principal, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.reload(); err != nil {
		return server.Principal{}, err
	}
	h := hashToken(tok)
	var found *tokenEntry
	for i := range t.entries {
		if subtle.ConstantTimeCompare(h[:], t.entries[i].hash[:]) == 1 {
			found = &t.entries[i]
		}
	}
	if found == nil {
		return server.Principal{}, server.ErrUnauthenticated
	}
	return server.Principal{
		User:   remote.User{ID: "owner", Name: "owner"},
		Device: remote.Device{ID: "t-" + hex.EncodeToString(found.hash[:4]), Name: found.name},
		Scopes: slices.Clone(found.scopes),
	}, nil
}

// Revoke removes the token's line.
func (t *TokenFile) Revoke(_ context.Context, tok string) error {
	h := hashToken(tok)
	err := t.update(func(es []tokenEntry) ([]tokenEntry, error) {
		return slices.DeleteFunc(es, func(e tokenEntry) bool { return e.hash == h }), nil
	})
	return err
}

// update changes the file under a lock shared with other processes (the
// `token` commands and a running server).
func (t *TokenFile) update(fn func([]tokenEntry) ([]tokenEntry, error)) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	lock := flock.New(t.path + ".lock")
	if err := lock.Lock(); err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	t.fi = nil // force a re-read under the lock
	if err := t.reload(); err != nil {
		return err
	}
	es, err := fn(slices.Clone(t.entries))
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# todotil serve tokens: <sha256 of token> <scopes> <name>. Manage with `todotil serve token`.\n")
	for _, e := range es {
		fmt.Fprintf(&buf, "%s %s %s\n", hex.EncodeToString(e.hash[:]), strings.Join(e.scopes, ","), e.name)
	}
	if err := config.WriteFileAtomic(t.path, buf.Bytes()); err != nil {
		return err
	}
	t.entries = es
	t.fi = nil
	return nil
}

var tokenName = regexp.MustCompile(`^[A-Za-z0-9._@-]{1,64}$`)

// NewToken creates a token named name and returns it. It is shown once;
// only its hash is kept.
func (t *TokenFile) NewToken(name string, readOnly bool) (string, error) {
	if !tokenName.MatchString(name) {
		return "", fmt.Errorf("invalid token name %q: use up to 64 letters, digits and . _ @ -", name)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := remote.TokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	scopes := []string{remote.ScopeRead, remote.ScopeWrite}
	if readOnly {
		scopes = []string{remote.ScopeRead}
	}
	err := t.update(func(es []tokenEntry) ([]tokenEntry, error) {
		if slices.ContainsFunc(es, func(e tokenEntry) bool { return e.name == name }) {
			return nil, fmt.Errorf("a token named %q exists: remove it first", name)
		}
		return append(es, tokenEntry{hash: hashToken(tok), scopes: scopes, name: name}), nil
	})
	return tok, err
}

// RemoveToken deletes the token named name.
func (t *TokenFile) RemoveToken(name string) error {
	err := t.update(func(es []tokenEntry) ([]tokenEntry, error) {
		n := len(es)
		es = slices.DeleteFunc(es, func(e tokenEntry) bool { return e.name == name })
		if len(es) == n {
			return nil, fmt.Errorf("no token named %q", name)
		}
		return es, nil
	})
	return err
}

// TokenInfo describes a token without revealing it.
type TokenInfo struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

// List returns the tokens' names and scopes.
func (t *TokenFile) List() ([]TokenInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.reload(); err != nil {
		return nil, err
	}
	out := make([]TokenInfo, len(t.entries))
	for i, e := range t.entries {
		out[i] = TokenInfo{Name: e.name, Scopes: e.scopes}
	}
	return out, nil
}
