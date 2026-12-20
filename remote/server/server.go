package server

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/relloyd/todotil/remote"
	"github.com/relloyd/todotil/todo"
)

// Config sets up a Server.
type Config struct {
	Store Store
	Auth  Auth
	// Devices enables device sign-in; nil leaves it out of discovery.
	Devices DeviceFlow
	// API is the public URL of the API, for discovery. Routes are served
	// under its path, or under /v1/ when it has none. Empty derives it from
	// each request's host, with path /v1/.
	API string
	// Limits bounds requests; zero fields take remote.DefaultLimits.
	Limits remote.Limits
	// MinFormat and MaxFormat bound the data formats accepted (defaults:
	// 3 and todo.FormatVersion).
	MinFormat, MaxFormat int
	// Name identifies the server in discovery.
	Name string
	// Now is the clock (default time.Now).
	Now func() time.Time
	// Logf logs unexpected errors (default log.Printf).
	Logf func(format string, args ...any)
	// PollEvery is how often a waiting long poll re-reads the store, so
	// writes by another instance of the server are seen (default 2s).
	PollEvery time.Duration
	// ClientIP names the client a request comes from, for limiting failed
	// sign-ins (default: the connection's address). Behind a proxy, return
	// the address the proxy reports.
	ClientIP func(*http.Request) string
}

// Server implements the protocol.
type Server struct {
	cfg      Config
	mux      *http.ServeMux
	waiters  notifier
	failures failures
	stopping chan struct{}
	stopOnce sync.Once
}

// Stop answers every waiting long poll at once, with what it has, so a
// graceful shutdown needn't wait out their timeouts. Register it with
// http.Server.RegisterOnShutdown. New long polls then answer at once too.
func (s *Server) Stop() { s.stopOnce.Do(func() { close(s.stopping) }) }

// New builds a Server. Store and Auth are required.
func New(cfg Config) *Server {
	d := remote.DefaultLimits()
	l := &cfg.Limits
	l.TxBytes = cmp.Or(l.TxBytes, d.TxBytes)
	l.TxEvents = cmp.Or(l.TxEvents, d.TxEvents)
	l.ImportBytes = cmp.Or(l.ImportBytes, d.ImportBytes)
	l.WaitSeconds = cmp.Or(l.WaitSeconds, d.WaitSeconds)
	cfg.MinFormat = cmp.Or(cfg.MinFormat, 3)
	cfg.MaxFormat = cmp.Or(cfg.MaxFormat, todo.FormatVersion)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = log.Printf
	}
	cfg.PollEvery = cmp.Or(cfg.PollEvery, 2*time.Second)
	cfg.API = normaliseAPI(cfg.API)
	if cfg.ClientIP == nil {
		cfg.ClientIP = remoteHost
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux(), stopping: make(chan struct{})}
	p := s.apiPath()
	s.mux.HandleFunc("GET "+remote.WellKnownPath, s.discovery)
	s.mux.HandleFunc("POST "+p+"device", s.deviceStart)
	s.mux.HandleFunc("POST "+p+"device/token", s.deviceToken)
	s.mux.HandleFunc("GET "+p+"whoami", s.authed(s.whoami))
	s.mux.HandleFunc("POST "+p+"sign-out", s.authed(s.signOut))
	s.mux.HandleFunc("GET "+p+"contexts", s.authed(s.listContexts))
	s.mux.HandleFunc("POST "+p+"contexts", s.authed(s.createContext))
	s.mux.HandleFunc("GET "+p+"contexts/{id}", s.authed(s.getContext))
	s.mux.HandleFunc("PATCH "+p+"contexts/{id}", s.authed(s.renameContext))
	s.mux.HandleFunc("DELETE "+p+"contexts/{id}", s.authed(s.archiveContext))
	s.mux.HandleFunc("GET "+p+"contexts/{id}/tx", s.authed(s.read))
	s.mux.HandleFunc("POST "+p+"contexts/{id}/tx", s.authed(s.append))
	s.mux.HandleFunc("GET "+p+"contexts/{id}/snapshot", s.authed(s.snapshot))
	s.mux.HandleFunc("POST "+p+"contexts/{id}/import", s.authed(s.importTx))
	s.mux.HandleFunc("GET "+p+"contexts/{id}/export", s.authed(s.export))
	return s
}

// ServeHTTP routes a request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if v := r.Header.Get(remote.HeaderProtocol); v != "" && v != strconv.Itoa(remote.Protocol) {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "unsupported protocol "+v)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// normaliseAPI gives a configured API URL a path ending in "/", using
// /v1/ when it has none, so the routes and the URL in discovery agree.
func normaliseAPI(api string) string {
	if api == "" {
		return ""
	}
	u, err := url.Parse(api)
	if err != nil {
		return api
	}
	if u.Path == "" {
		u.Path = "/v1/"
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/"
	u.RawPath = ""
	return u.String()
}

func (s *Server) apiPath() string {
	if s.cfg.API != "" {
		if u, err := url.Parse(s.cfg.API); err == nil {
			return u.Path
		}
	}
	return "/v1/"
}

func (s *Server) apiURL(r *http.Request) string {
	if s.cfg.API != "" {
		return s.cfg.API
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host + s.apiPath()
}

func (s *Server) discovery(w http.ResponseWriter, r *http.Request) {
	api := s.apiURL(r)
	d := remote.Discovery{
		Protocol: []int{remote.Protocol},
		API:      api,
		Formats:  remote.Formats{Min: s.cfg.MinFormat, Max: s.cfg.MaxFormat},
		Limits:   s.cfg.Limits,
		Features: []string{},
		Server:   s.cfg.Name,
	}
	if s.cfg.Devices != nil {
		d.SignIn = &remote.SignIn{DeviceAuthorization: api + "device", Token: api + "device/token"}
	}
	writeJSON(w, http.StatusOK, d)
}

// --- auth -------------------------------------------------------------

type principalKey struct{}

func (s *Server) authed(h func(http.ResponseWriter, *http.Request, Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		client := s.cfg.ClientIP(r)
		if wait := s.failures.wait(client, s.cfg.Now()); wait > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int((wait+time.Second-1)/time.Second)))
			writeError(w, http.StatusTooManyRequests, remote.CodeRateLimited, "too many failed sign-ins; try again later")
			return
		}
		tok, ok := bearer(r)
		if !ok {
			unauthenticated(w, "missing bearer token")
			return
		}
		p, err := s.cfg.Auth.Authenticate(r.Context(), tok)
		if err != nil {
			if errors.Is(err, ErrUnauthenticated) {
				s.failures.fail(client, s.cfg.Now())
				unauthenticated(w, "unknown, expired or revoked token")
				return
			}
			s.internal(w, r, err)
			return
		}
		h(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, tok)), p)
	}
}

func bearer(r *http.Request) (string, bool) {
	a := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(a, "Bearer ")
	tok = strings.TrimSpace(tok)
	return tok, ok && tok != ""
}

func unauthenticated(w http.ResponseWriter, msg string) {
	w.Header().Set("WWW-Authenticate", `Bearer realm="todotil"`)
	writeError(w, http.StatusUnauthorized, remote.CodeUnauthenticated, msg)
}

func (s *Server) whoami(w http.ResponseWriter, _ *http.Request, p Principal) {
	writeJSON(w, http.StatusOK, remote.WhoAmI{User: p.User, Device: p.Device, Scopes: p.Scopes, ExpiresAt: p.ExpiresAt})
}

func (s *Server) signOut(w http.ResponseWriter, r *http.Request, _ Principal) {
	tok, _ := r.Context().Value(principalKey{}).(string)
	if err := s.cfg.Auth.Revoke(r.Context(), tok); err != nil && !errors.Is(err, ErrUnauthenticated) {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deviceStart(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Devices == nil {
		writeError(w, http.StatusNotFound, remote.CodeNotFound, "this server has no device sign-in")
		return
	}
	var in remote.DeviceStart
	if err := decodeJSON(w, r, 4<<10, &in); err != nil {
		return
	}
	dc, err := s.cfg.Devices.Start(r.Context(), strings.TrimSpace(in.ClientName))
	if err != nil {
		s.deviceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, dc)
}

func (s *Server) deviceToken(w http.ResponseWriter, r *http.Request) {
	if s.cfg.Devices == nil {
		writeError(w, http.StatusNotFound, remote.CodeNotFound, "this server has no device sign-in")
		return
	}
	var in remote.DeviceTokenRequest
	if err := decodeJSON(w, r, 4<<10, &in); err != nil {
		return
	}
	t, err := s.cfg.Devices.Token(r.Context(), in.DeviceCode)
	if err != nil {
		s.deviceError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) deviceError(w http.ResponseWriter, r *http.Request, err error) {
	var oe *remote.OAuthError
	if errors.As(err, &oe) {
		writeJSON(w, http.StatusBadRequest, oe)
		return
	}
	var pe *remote.Error
	if errors.As(err, &pe) {
		writeError(w, cmp.Or(pe.Status, http.StatusBadRequest), pe.Code, pe.Message)
		return
	}
	s.internal(w, r, err)
}

// --- contexts ---------------------------------------------------------

func (s *Server) listContexts(w http.ResponseWriter, r *http.Request, p Principal) {
	cs, err := s.cfg.Store.Contexts(r.Context(), p)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, remote.ContextList{Contexts: nonNil(cs)})
}

func (s *Server) getContext(w http.ResponseWriter, r *http.Request, p Principal) {
	c, err := s.cfg.Store.Context(r.Context(), p, r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) createContext(w http.ResponseWriter, r *http.Request, p Principal) {
	if !p.Can(remote.ScopeWrite) {
		writeError(w, http.StatusForbidden, remote.CodeForbidden, "read-only token")
		return
	}
	var in remote.NewContext
	if err := decodeJSON(w, r, 4<<10, &in); err != nil {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "a context needs a name of up to 100 characters")
		return
	}
	c, err := s.cfg.Store.CreateContext(r.Context(), p, ContextID(cmp.Or(in.ID, name)), name)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) renameContext(w http.ResponseWriter, r *http.Request, p Principal) {
	if !p.Can(remote.ScopeWrite) {
		writeError(w, http.StatusForbidden, remote.CodeForbidden, "read-only token")
		return
	}
	var in remote.NewContext
	if err := decodeJSON(w, r, 4<<10, &in); err != nil {
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "a context needs a name of up to 100 characters")
		return
	}
	c, err := s.cfg.Store.RenameContext(r.Context(), p, r.PathValue("id"), name)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) archiveContext(w http.ResponseWriter, r *http.Request, p Principal) {
	if !p.Can(remote.ScopeWrite) {
		writeError(w, http.StatusForbidden, remote.CodeForbidden, "read-only token")
		return
	}
	if err := s.cfg.Store.ArchiveContext(r.Context(), p, r.PathValue("id")); err != nil {
		s.storeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

var idChars = regexp.MustCompile(`[^a-z0-9]+`)

// ContextID turns a suggestion or a name into an ID: 1–64 characters from
// [a-z0-9-]. Stores still make it unique.
func ContextID(s string) string {
	id := strings.Trim(idChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(id) > 64 {
		id = strings.TrimRight(id[:64], "-")
	}
	return cmp.Or(id, "context")
}

// --- reading ----------------------------------------------------------

// clientFormat is the Todotil-Format the client sent, or MinFormat.
func (s *Server) clientFormat(r *http.Request) (int, bool) {
	v := r.Header.Get(remote.HeaderFormat)
	if v == "" {
		return s.cfg.MinFormat, true
	}
	n, err := strconv.Atoi(v)
	return n, err == nil && n > 0
}

// open loads the context and checks the client may read it.
func (s *Server) open(w http.ResponseWriter, r *http.Request, p Principal) (remote.Context, int, bool) {
	f, ok := s.clientFormat(r)
	if !ok {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "bad "+remote.HeaderFormat+" header")
		return remote.Context{}, 0, false
	}
	c, err := s.cfg.Store.Context(r.Context(), p, r.PathValue("id"))
	if err != nil {
		s.storeError(w, r, err)
		return remote.Context{}, 0, false
	}
	if f < c.Format || f < s.cfg.MinFormat {
		writeError(w, http.StatusUpgradeRequired, remote.CodeClientTooOld,
			fmt.Sprintf("this context holds format %d data and the client reads up to %d: upgrade todotil", max(c.Format, s.cfg.MinFormat), f))
		return remote.Context{}, 0, false
	}
	return c, f, true
}

func (s *Server) read(w http.ResponseWriter, r *http.Request, p Principal) {
	c, _, ok := s.open(w, r, p)
	if !ok {
		return
	}
	q := r.URL.Query()
	after, err := strconv.ParseUint(cmp.Or(q.Get("after"), "0"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "bad after")
		return
	}
	limit, err := strconv.Atoi(cmp.Or(q.Get("limit"), "500"))
	if err != nil || limit < 1 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "bad limit")
		return
	}
	limit = min(limit, 1000)
	wait, err := strconv.Atoi(cmp.Or(q.Get("wait"), "0"))
	if err != nil || wait < 0 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "bad wait")
		return
	}
	wait = min(wait, s.cfg.Limits.WaitSeconds)

	ctx := r.Context()
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		woken := s.waiters.wait(c.ID)
		txs, head, err := s.cfg.Store.Read(ctx, c.ID, after, limit+1)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		left := time.Until(deadline)
		select {
		case <-s.stopping:
			left = 0
		default:
		}
		// after beyond the head means the client holds history this server
		// doesn't (say, the server was restored from a backup): answer at
		// once, so it finds out now rather than when the wait is up.
		if len(txs) > 0 || left <= 0 || after > head {
			more := len(txs) > limit
			if more {
				txs = txs[:limit]
			}
			writeJSON(w, http.StatusOK, remote.TxPage{Head: head, Txs: nonNil(txs), More: more})
			return
		}
		t := time.NewTimer(min(left, s.cfg.PollEvery))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-woken:
		case <-s.stopping:
		case <-t.C:
		}
		t.Stop()
	}
}

// replay builds the snapshot of a context from its whole log.
func (s *Server) replay(ctx context.Context, id string) (remote.Snapshot, error) {
	type entry struct {
		version uint64
		by      string
		item    json.RawMessage
	}
	items := map[string]entry{}
	links := map[string]string{}
	var seq uint64
	for {
		txs, head, err := s.cfg.Store.Read(ctx, id, seq, 1000)
		if err != nil {
			return remote.Snapshot{}, err
		}
		for _, tx := range txs {
			for _, e := range tx.Events {
				switch e.Op {
				case todo.OpPut:
					item, err := e.Item()
					if err != nil {
						return remote.Snapshot{}, fmt.Errorf("tx %d: %w", tx.Seq, err)
					}
					items[e.ItemID] = entry{tx.Seq, e.By, item}
				case todo.OpDel:
					delete(items, e.ItemID)
				case todo.OpLink:
					links[e.URL] = e.Title
				}
			}
			seq = tx.Seq
		}
		if len(txs) == 0 || seq >= head {
			snap := remote.Snapshot{Seq: seq, Items: []remote.SnapshotItem{}, Links: []remote.Link{}}
			// In the order they were last written, so a snapshot
			// replays like the log would.
			for _, id := range slices.SortedFunc(maps.Keys(items), func(a, b string) int {
				return cmp.Or(cmp.Compare(items[a].version, items[b].version), cmp.Compare(a, b))
			}) {
				e := items[id]
				snap.Items = append(snap.Items, remote.SnapshotItem{Version: e.version, By: e.by, Item: e.item})
			}
			for _, u := range slices.Sorted(maps.Keys(links)) {
				snap.Links = append(snap.Links, remote.Link{URL: u, Title: links[u]})
			}
			return snap, nil
		}
	}
}

func (s *Server) snapshot(w http.ResponseWriter, r *http.Request, p Principal) {
	c, _, ok := s.open(w, r, p)
	if !ok {
		return
	}
	snap, err := s.replay(r.Context(), c.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	snap.Format = c.Format
	if !strings.Contains(r.Header.Get("Accept"), remote.NDJSON) {
		writeJSON(w, http.StatusOK, snap)
		return
	}
	w.Header().Set("Content-Type", remote.NDJSON)
	enc := json.NewEncoder(w)
	_ = enc.Encode(remote.SnapshotHeader{Seq: snap.Seq, Format: snap.Format})
	for _, it := range snap.Items {
		_ = enc.Encode(remote.SnapshotLine{Version: it.Version, By: it.By, Item: it.Item})
	}
	for _, l := range snap.Links {
		_ = enc.Encode(remote.SnapshotLine{Link: &l})
	}
}

func (s *Server) export(w http.ResponseWriter, r *http.Request, p Principal) {
	c, _, ok := s.open(w, r, p)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", remote.NDJSON)
	enc := json.NewEncoder(w)
	var seq uint64
	for {
		txs, head, err := s.cfg.Store.Read(r.Context(), c.ID, seq, 1000)
		if err != nil {
			s.cfg.Logf("todotil server: export %s: %v", c.ID, err)
			return // the body has started; a short export is detectable by seq
		}
		for _, tx := range txs {
			_ = enc.Encode(tx)
			seq = tx.Seq
		}
		if len(txs) == 0 || seq >= head {
			return
		}
	}
}

// --- writing ----------------------------------------------------------

var itemID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// checkEvents validates the envelope of each event.
func checkEvents(events []remote.Event) error {
	for i, e := range events {
		switch e.Op {
		case todo.OpPut:
			if !itemID.MatchString(e.ItemID) {
				return fmt.Errorf("event %d: put needs an item with an ID of 1-64 characters from [A-Za-z0-9_-]", i)
			}
		case todo.OpDel:
			if !itemID.MatchString(e.ItemID) {
				return fmt.Errorf("event %d: del needs an ID of 1-64 characters from [A-Za-z0-9_-]", i)
			}
		case todo.OpLink:
			if e.URL == "" {
				return fmt.Errorf("event %d: link needs a url", i)
			}
		default:
			return fmt.Errorf("event %d: unknown op %q", i, e.Op)
		}
	}
	return nil
}

// requestHash identifies a write by its content.
func requestHash(base map[string]uint64, events []remote.Event) string {
	b, _ := json.Marshal(struct {
		Base   map[string]uint64 `json:"base"`
		Events []remote.Event    `json:"events"`
	}{base, events}) // map keys marshal sorted, so this is deterministic
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// writeCheck is the checks every write shares: scope, role, format.
func (s *Server) writeCheck(w http.ResponseWriter, r *http.Request, p Principal) (remote.Context, int, bool) {
	c, f, ok := s.open(w, r, p)
	if !ok {
		return c, f, false
	}
	if !p.Can(remote.ScopeWrite) || !c.CanWrite() {
		writeError(w, http.StatusForbidden, remote.CodeForbidden, "this token or role can't write to "+c.ID)
		return c, f, false
	}
	if f > s.cfg.MaxFormat {
		writeError(w, http.StatusConflict, remote.CodeServerTooOld,
			fmt.Sprintf("the client writes format %d and this server accepts up to %d: upgrade the server first", f, s.cfg.MaxFormat))
		return c, f, false
	}
	return c, f, true
}

// outcome carries what decide found out of the store's critical section.
type outcome struct {
	appended  remote.Appended
	conflicts []string
	head      uint64
}

var (
	errKeyReused = errors.New("key reused")
	errConflict  = errors.New("conflict")
	errNotEmpty  = errors.New("not empty")
	errStaleFmt  = errors.New("client too old")
)

func (s *Server) append(w http.ResponseWriter, r *http.Request, p Principal) {
	c, f, ok := s.writeCheck(w, r, p)
	if !ok {
		return
	}
	var in remote.Append
	if err := decodeJSON(w, r, s.cfg.Limits.TxBytes, &in); err != nil {
		return
	}
	switch {
	case in.Key == "" || len(in.Key) > 128:
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "a write needs a key of up to 128 characters")
		return
	case len(in.Events) == 0 || len(in.Events) > s.cfg.Limits.TxEvents:
		writeError(w, http.StatusBadRequest, remote.CodeTooLarge, fmt.Sprintf("a write holds 1 to %d events", s.cfg.Limits.TxEvents))
		return
	}
	if err := checkEvents(in.Events); err != nil {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, err.Error())
		return
	}
	for _, id := range remote.TouchedIDs(in.Events) {
		if _, ok := in.Base[id]; !ok {
			writeError(w, http.StatusBadRequest, remote.CodeMissingBase, "base has no version for item "+id)
			return
		}
	}
	hash := requestHash(in.Base, in.Events)
	var out outcome
	err := s.cfg.Store.Append(r.Context(), c.ID, func(st State) (*Stored, int, error) {
		out = outcome{head: st.Head()}
		prev, err := st.ByKey(in.Key)
		if err != nil {
			return nil, 0, err
		}
		if prev != nil {
			if prev.Hash != hash {
				return nil, 0, errKeyReused
			}
			out.appended = remote.Appended{Seq: prev.Seq, At: prev.At, Duplicate: true}
			return nil, 0, nil
		}
		if f < st.Format() {
			return nil, 0, errStaleFmt
		}
		for _, id := range slices.Sorted(maps.Keys(in.Base)) {
			v, err := st.Version(id)
			if err != nil {
				return nil, 0, err
			}
			if v != in.Base[id] {
				out.conflicts = append(out.conflicts, id)
			}
		}
		if len(out.conflicts) > 0 {
			return nil, 0, errConflict
		}
		tx, err := s.newTx(st.Head()+1, in.Key, p, in.Events)
		if err != nil {
			return nil, 0, err
		}
		out.appended = remote.Appended{Seq: tx.Seq, At: tx.At}
		return &Stored{Tx: tx, Hash: hash}, f, nil
	})
	switch {
	case errors.Is(err, errKeyReused):
		writeError(w, http.StatusUnprocessableEntity, remote.CodeKeyReused, "this key was used for a different write")
	case errors.Is(err, errStaleFmt):
		writeError(w, http.StatusUpgradeRequired, remote.CodeClientTooOld, "this context now holds newer data: upgrade todotil")
	case errors.Is(err, errConflict):
		s.conflict(w, r, c.ID, in.After, out.conflicts)
	case err != nil:
		s.storeError(w, r, err)
	default:
		status := http.StatusCreated
		if out.appended.Duplicate {
			status = http.StatusOK
		} else {
			s.waiters.notify(c.ID)
		}
		writeJSON(w, status, out.appended)
	}
}

// newTx stamps a write as transaction seq: each event's tx becomes seq, and
// nothing else in it changes.
func (s *Server) newTx(seq uint64, key string, p Principal, events []remote.Event) (remote.Tx, error) {
	evs := make([]remote.Event, len(events))
	for i, e := range events {
		var err error
		if evs[i], err = e.WithTx(seq); err != nil {
			return remote.Tx{}, err
		}
	}
	return remote.Tx{Seq: seq, Key: key, At: s.cfg.Now().UTC(), Device: p.Device.ID, Events: evs}, nil
}

func (s *Server) conflict(w http.ResponseWriter, r *http.Request, id string, after uint64, conflicts []string) {
	txs, head, err := s.cfg.Store.Read(r.Context(), id, after, 501)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	more := len(txs) > 500
	if more {
		txs = txs[:500]
	}
	writeJSON(w, http.StatusConflict, remote.ConflictBody{
		ErrorBody: remote.ErrorBody{Error: remote.Error{Code: remote.CodeConflict,
			Message: "changed since the versions in base: " + strings.Join(conflicts, ", ")}},
		Conflicts: conflicts, Head: head, Txs: nonNil(txs), More: more,
	})
}

func (s *Server) importTx(w http.ResponseWriter, r *http.Request, p Principal) {
	c, f, ok := s.writeCheck(w, r, p)
	if !ok {
		return
	}
	key := r.Header.Get(remote.HeaderIdempotency)
	if key == "" || len(key) > 128 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "an import needs an "+remote.HeaderIdempotency+" header")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Limits.ImportBytes)
	sc := bufio.NewScanner(r.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var events []remote.Event
	// The context takes the newest format in the file or the client's,
	// whichever is higher, so older clients can't read data newer than
	// the format the context reports.
	format := f
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var e remote.Event
		if err := json.Unmarshal(line, &e); err != nil {
			writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "line "+strconv.Itoa(n)+": "+err.Error())
			return
		}
		if e.Op == todo.OpMeta {
			if e.Format > s.cfg.MaxFormat {
				writeError(w, http.StatusConflict, remote.CodeServerTooOld, fmt.Sprintf("the import is format %d; this server accepts up to %d", e.Format, s.cfg.MaxFormat))
				return
			}
			format = max(format, e.Format)
			continue
		}
		events = append(events, e)
	}
	if err := sc.Err(); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, remote.CodeTooLarge, "import over the size limit")
			return
		}
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, err.Error())
		return
	}
	if len(events) == 0 {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "nothing to import")
		return
	}
	if err := checkEvents(events); err != nil {
		writeError(w, http.StatusBadRequest, remote.CodeBadRequest, err.Error())
		return
	}
	hash := requestHash(nil, events)
	var seq uint64
	dup := false
	err := s.cfg.Store.Append(r.Context(), c.ID, func(st State) (*Stored, int, error) {
		prev, err := st.ByKey(key)
		if err != nil {
			return nil, 0, err
		}
		if prev != nil {
			if prev.Hash != hash {
				return nil, 0, errKeyReused
			}
			seq, dup = prev.Seq, true
			return nil, 0, nil
		}
		if st.Head() != 0 {
			return nil, 0, errNotEmpty
		}
		tx, err := s.newTx(1, key, p, events)
		if err != nil {
			return nil, 0, err
		}
		seq = 1
		return &Stored{Tx: tx, Hash: hash}, format, nil
	})
	switch {
	case errors.Is(err, errKeyReused):
		writeError(w, http.StatusUnprocessableEntity, remote.CodeKeyReused, "this key was used for a different write")
		return
	case errors.Is(err, errNotEmpty):
		writeError(w, http.StatusConflict, remote.CodeConflict, "import only into an empty context")
		return
	case err != nil:
		s.storeError(w, r, err)
		return
	}
	live := map[string]bool{}
	for _, e := range events {
		switch e.Op {
		case todo.OpPut:
			live[e.ItemID] = true
		case todo.OpDel:
			delete(live, e.ItemID)
		}
	}
	status := http.StatusOK
	if !dup {
		status = http.StatusCreated
		s.waiters.notify(c.ID)
	}
	writeJSON(w, status, remote.Imported{Seq: seq, Items: len(live), Events: len(events)})
}

// --- helpers ----------------------------------------------------------

func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	err := json.NewDecoder(r.Body).Decode(v)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeError(w, http.StatusRequestEntityTooLarge, remote.CodeTooLarge, "request over the size limit")
		} else {
			writeError(w, http.StatusBadRequest, remote.CodeBadRequest, "bad JSON: "+err.Error())
		}
	}
	return err
}

func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		writeError(w, http.StatusNotFound, remote.CodeNotFound, "no such context")
	case errors.Is(err, ErrForbidden):
		writeError(w, http.StatusForbidden, remote.CodeForbidden, "not allowed")
	case errors.Is(err, context.Canceled):
	default:
		var pe *remote.Error
		if errors.As(err, &pe) {
			writeError(w, cmp.Or(pe.Status, http.StatusBadRequest), pe.Code, pe.Message)
			return
		}
		s.internal(w, r, err)
	}
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.cfg.Logf("todotil server: %s %s: %v", r.Method, r.URL.Path, err)
	writeError(w, http.StatusInternalServerError, remote.CodeInternal, "internal error")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, remote.ErrorBody{Error: remote.Error{Code: code, Message: msg}})
}

// nonNil makes an empty list encode as [] rather than null.
func nonNil[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// notifier wakes long polls when a context gets a new transaction.
type notifier struct {
	mu sync.Mutex
	ch map[string]chan struct{}
}

func (n *notifier) wait(id string) <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = map[string]chan struct{}{}
	}
	c, ok := n.ch[id]
	if !ok {
		c = make(chan struct{})
		n.ch[id] = c
	}
	return c
}

func (n *notifier) notify(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if c, ok := n.ch[id]; ok {
		close(c)
		delete(n.ch, id)
	}
}
