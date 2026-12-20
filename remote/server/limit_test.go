package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/relloyd/todotil/remote"
)

type oneToken string

func (o oneToken) Authenticate(_ context.Context, tok string) (Principal, error) {
	if tok != string(o) {
		return Principal{}, ErrUnauthenticated
	}
	return Principal{User: remote.User{ID: "u"}, Scopes: []string{remote.ScopeRead}}, nil
}

func (oneToken) Revoke(context.Context, string) error { return nil }

func TestFailedSignInsAreLimited(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := New(Config{Auth: oneToken("good"), Now: func() time.Time { return now }})
	call := func(tok, from string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/v1/whoami", nil)
		r.RemoteAddr = from + ":1234"
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	for range failBurst {
		assert.Equal(t, http.StatusUnauthorized, call("bad", "10.0.0.1").Code)
	}
	w := call("good", "10.0.0.1")
	assert.Equal(t, http.StatusTooManyRequests, w.Code, "refused before the token is checked")
	assert.Equal(t, "3", w.Header().Get("Retry-After"))
	assert.Equal(t, http.StatusOK, call("good", "10.0.0.2").Code, "other clients are unaffected")

	now = now.Add(failRefill)
	assert.Equal(t, http.StatusOK, call("good", "10.0.0.1").Code, "one attempt back after a refill")
	assert.Equal(t, http.StatusUnauthorized, call("bad", "10.0.0.1").Code)
	assert.Equal(t, http.StatusTooManyRequests, call("bad", "10.0.0.1").Code)

	now = now.Add(failBurst * failRefill)
	assert.Equal(t, http.StatusUnauthorized, call("bad", "10.0.0.1").Code, "fully refilled")
	now = now.Add(2 * time.Minute)
	call("bad", "10.0.0.3") // sweeps
	assert.Len(t, s.failures.clients, 1, "refilled clients are forgotten")
}
