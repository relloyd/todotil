package remote

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/relloyd/todotil/todo"
)

// Client makes typed protocol calls. It holds no state beyond its settings,
// so one Client can serve many goroutines.
type Client struct {
	// API is the base URL from discovery, ending in "/".
	API string
	// Token is the bearer token; empty for unauthenticated calls.
	Token string
	// Format is the data format the client understands (default
	// todo.FormatVersion).
	Format int
	// HTTP makes the requests (default: a client without a timeout, since
	// long polls hold requests open; use contexts for deadlines).
	HTTP *http.Client
	// UserAgent identifies the client, for the server's logs.
	UserAgent string
}

// Discover fetches the discovery document for what the user typed: a host
// ("todo.example.com") or a URL. HTTPS is required except for localhost.
func Discover(ctx context.Context, hc *http.Client, where string) (Discovery, *url.URL, error) {
	u, err := BaseURL(where)
	if err != nil {
		return Discovery{}, nil, err
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	wk := u.ResolveReference(&url.URL{Path: WellKnownPath})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wk.String(), nil)
	if err != nil {
		return Discovery{}, nil, err
	}
	req.Header.Set(HeaderProtocol, strconv.Itoa(Protocol))
	resp, err := hc.Do(req)
	if err != nil {
		return Discovery{}, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Discovery{}, nil, fmt.Errorf("%s: %s (is this a todotil server?)", wk, resp.Status)
	}
	var d Discovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return Discovery{}, nil, fmt.Errorf("%s: %w", wk, err)
	}
	if !containsInt(d.Protocol, Protocol) {
		return Discovery{}, nil, fmt.Errorf("%s speaks protocol %v, this todotil speaks %d", u.Host, d.Protocol, Protocol)
	}
	api, err := url.Parse(d.API)
	if err != nil || api.Host == "" {
		return Discovery{}, nil, fmt.Errorf("%s: bad api URL %q", wk, d.API)
	}
	if err := checkScheme(api); err != nil {
		return Discovery{}, nil, err
	}
	if !strings.HasSuffix(api.Path, "/") {
		api.Path += "/"
	}
	d.API = api.String()
	return d, u, nil
}

// BaseURL turns what the user typed into a server URL, checking that it
// uses HTTPS unless it is local.
func BaseURL(where string) (*url.URL, error) {
	where = strings.TrimSpace(where)
	if where == "" {
		return nil, errors.New("no server given")
	}
	if !strings.Contains(where, "://") {
		host := where
		if h, _, err := net.SplitHostPort(where); err == nil {
			host = h
		}
		scheme := "https"
		if isLocal(strings.Split(host, "/")[0]) {
			scheme = "http"
		}
		where = scheme + "://" + where
	}
	u, err := url.Parse(where)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("not a server address: %q", where)
	}
	if err := checkScheme(u); err != nil {
		return nil, err
	}
	u.Path, u.RawQuery, u.Fragment = "/", "", ""
	return u, nil
}

func checkScheme(u *url.URL) error {
	switch {
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && isLocal(u.Hostname()):
		return nil
	}
	return fmt.Errorf("%s: todotil servers need https (plain http only for localhost)", u.Redacted())
}

func isLocal(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func (c *Client) format() int {
	if c.Format > 0 {
		return c.Format
	}
	return todo.FormatVersion
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

// request builds a request against the API base. path is relative ("contexts").
func (c *Client) request(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Request, error) {
	base, err := url.Parse(c.API)
	if err != nil {
		return nil, err
	}
	// path is already escaped (IDs go through url.PathEscape), so parse it
	// rather than put it in URL.Path, which would escape it a second time.
	ref, err := url.Parse(path)
	if err != nil {
		return nil, err
	}
	u := base.ResolveReference(ref)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderProtocol, strconv.Itoa(Protocol))
	req.Header.Set(HeaderFormat, strconv.Itoa(c.format()))
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return req, nil
}

// do sends a JSON request and decodes a JSON answer into out (if not nil).
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ct := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, ct = bytes.NewReader(b), "application/json"
	}
	req, err := c.request(ctx, method, path, body, ct)
	if err != nil {
		return err
	}
	return c.send(req, out)
}

func (c *Client) send(req *http.Request, out any) error {
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// readError turns a non-2xx answer into an *Error or *ConflictError.
func readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	e := &Error{Status: resp.StatusCode}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if s, err := strconv.Atoi(ra); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
	}
	var cb ConflictBody
	if err := json.Unmarshal(b, &cb); err != nil || cb.Error.Code == "" {
		e.Code, e.Message = CodeInternal, strings.TrimSpace(string(b))
		if e.Message == "" {
			e.Message = resp.Status
		}
		if resp.StatusCode == http.StatusUnauthorized {
			e.Code = CodeUnauthenticated
		}
		return e
	}
	e.Code, e.Message = cb.Error.Code, cb.Error.Message
	if e.Code == CodeConflict && resp.StatusCode == http.StatusConflict {
		return &ConflictError{Err: e, Conflicts: cb.Conflicts, Page: TxPage{Head: cb.Head, Txs: cb.Txs, More: cb.More}}
	}
	return e
}

// IsCode reports whether err is a protocol error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}

// WhoAmI returns the user and device the token acts for.
func (c *Client) WhoAmI(ctx context.Context) (WhoAmI, error) {
	var w WhoAmI
	return w, c.do(ctx, http.MethodGet, "whoami", nil, &w)
}

// SignOut revokes the client's token.
func (c *Client) SignOut(ctx context.Context) error {
	return c.do(ctx, http.MethodPost, "sign-out", nil, nil)
}

// Contexts lists the contexts the token can reach.
func (c *Client) Contexts(ctx context.Context) ([]Context, error) {
	var l ContextList
	err := c.do(ctx, http.MethodGet, "contexts", nil, &l)
	return l.Contexts, err
}

// Context returns one context.
func (c *Client) Context(ctx context.Context, id string) (Context, error) {
	var cx Context
	return cx, c.do(ctx, http.MethodGet, "contexts/"+url.PathEscape(id), nil, &cx)
}

// CreateContext creates a context; the server may change the suggested ID.
func (c *Client) CreateContext(ctx context.Context, name, id string) (Context, error) {
	var cx Context
	return cx, c.do(ctx, http.MethodPost, "contexts", NewContext{Name: name, ID: id}, &cx)
}

// RenameContext changes a context's display name.
func (c *Client) RenameContext(ctx context.Context, id, name string) (Context, error) {
	var cx Context
	return cx, c.do(ctx, http.MethodPatch, "contexts/"+url.PathEscape(id), NewContext{Name: name}, &cx)
}

// ArchiveContext archives a context (owner only).
func (c *Client) ArchiveContext(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "contexts/"+url.PathEscape(id), nil, nil)
}

// Read returns transactions after seq after. wait > 0 makes it a long poll.
func (c *Client) Read(ctx context.Context, id string, after uint64, limit int, wait time.Duration) (TxPage, error) {
	q := url.Values{"after": {strconv.FormatUint(after, 10)}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if wait > 0 {
		q.Set("wait", strconv.Itoa(int(wait.Round(time.Second)/time.Second)))
	}
	var p TxPage
	return p, c.do(ctx, http.MethodGet, "contexts/"+url.PathEscape(id)+"/tx?"+q.Encode(), nil, &p)
}

// Append writes a transaction. A *ConflictError carries the missed
// transactions when a touched item has moved on.
func (c *Client) Append(ctx context.Context, id string, a Append) (Appended, error) {
	var out Appended
	return out, c.do(ctx, http.MethodPost, "contexts/"+url.PathEscape(id)+"/tx", a, &out)
}

// Snapshot fetches the board, as NDJSON, and assembles it.
func (c *Client) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	req, err := c.request(ctx, http.MethodGet, "contexts/"+url.PathEscape(id)+"/snapshot", nil, "")
	if err != nil {
		return Snapshot{}, err
	}
	req.Header.Set("Accept", NDJSON)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Snapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return Snapshot{}, readError(resp)
	}
	return ReadSnapshotNDJSON(resp.Body)
}

// SnapshotJSON fetches the board as one JSON document.
func (c *Client) SnapshotJSON(ctx context.Context, id string) (Snapshot, error) {
	var s Snapshot
	return s, c.do(ctx, http.MethodGet, "contexts/"+url.PathEscape(id)+"/snapshot", nil, &s)
}

// ReadSnapshotNDJSON assembles an NDJSON snapshot.
func ReadSnapshotNDJSON(r io.Reader) (Snapshot, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var s Snapshot
	first := true
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if first {
			var h SnapshotHeader
			if err := json.Unmarshal(line, &h); err != nil {
				return Snapshot{}, fmt.Errorf("snapshot header: %w", err)
			}
			s.Seq, s.Format, first = h.Seq, h.Format, false
			continue
		}
		var l SnapshotLine
		if err := json.Unmarshal(line, &l); err != nil {
			return Snapshot{}, fmt.Errorf("snapshot: %w", err)
		}
		switch {
		case l.Item != nil:
			s.Items = append(s.Items, SnapshotItem{Version: l.Version, By: l.By, Item: l.Item})
		case l.Link != nil:
			s.Links = append(s.Links, *l.Link)
		}
	}
	if first {
		return Snapshot{}, errors.New("snapshot: empty")
	}
	return s, sc.Err()
}

// Import loads events into an empty context as one transaction.
func (c *Client) Import(ctx context.Context, id, key string, events []todo.Event) (Imported, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range events {
		if err := enc.Encode(e); err != nil {
			return Imported{}, err
		}
	}
	req, err := c.request(ctx, http.MethodPost, "contexts/"+url.PathEscape(id)+"/import", &buf, NDJSON)
	if err != nil {
		return Imported{}, err
	}
	req.Header.Set(HeaderIdempotency, key)
	var out Imported
	return out, c.send(req, &out)
}

// Export returns a context's whole history.
func (c *Client) Export(ctx context.Context, id string) ([]Tx, error) {
	req, err := c.request(ctx, http.MethodGet, "contexts/"+url.PathEscape(id)+"/export", nil, "")
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", NDJSON)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, readError(resp)
	}
	var out []Tx
	dec := json.NewDecoder(resp.Body)
	for {
		var tx Tx
		if err := dec.Decode(&tx); errors.Is(err, io.EOF) {
			return out, nil
		} else if err != nil {
			return nil, err
		}
		out = append(out, tx)
	}
}

// StartDevice begins a device sign-in at the discovery's endpoint.
func StartDevice(ctx context.Context, hc *http.Client, endpoint, clientName string) (DeviceCode, error) {
	var dc DeviceCode
	err := postJSON(ctx, hc, endpoint, DeviceStart{ClientName: clientName}, &dc)
	return dc, err
}

// PollDevice asks once whether the device was approved. Until then it
// returns an *OAuthError (OAuthPending or OAuthSlowDown).
func PollDevice(ctx context.Context, hc *http.Client, endpoint, deviceCode string) (Token, error) {
	var t Token
	err := postJSON(ctx, hc, endpoint, DeviceTokenRequest{DeviceCode: deviceCode}, &t)
	return t, err
}

func postJSON(ctx context.Context, hc *http.Client, endpoint string, in, out any) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	if err := checkScheme(u); err != nil {
		return err
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(HeaderProtocol, strconv.Itoa(Protocol))
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		var oe OAuthError
		if json.Unmarshal(body, &oe) == nil && oe.Code != "" {
			return &oe
		}
		return readError(&http.Response{StatusCode: resp.StatusCode, Status: resp.Status, Header: resp.Header, Body: io.NopCloser(bytes.NewReader(body))})
	}
	return json.Unmarshal(body, out)
}
