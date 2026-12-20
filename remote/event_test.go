package remote

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/todo"
)

func TestEventEnvelope(t *testing.T) {
	tests := []struct {
		in                     string
		op                     todo.Op
		itemID, url, title, by string
		format                 int
	}{
		{in: `{"op":"put","by":"claude-1","item":{"id":"abc","title":"x"}}`, op: todo.OpPut, itemID: "abc", by: "claude-1"},
		{in: `{"op":"put","id":"not-this"}`, op: todo.OpPut},
		{in: `{"op":"del","id":"abc"}`, op: todo.OpDel, itemID: "abc"},
		{in: `{"op":"link","url":"https://e.com/","title":"E"}`, op: todo.OpLink, url: "https://e.com/", title: "E"},
		{in: `{"op":"meta","v":3}`, op: todo.OpMeta, format: 3},
	}
	for _, tt := range tests {
		var e Event
		require.NoError(t, json.Unmarshal([]byte(tt.in), &e), tt.in)
		assert.Equal(t, tt.op, e.Op, tt.in)
		assert.Equal(t, tt.itemID, e.ItemID, tt.in)
		assert.Equal(t, tt.url, e.URL, tt.in)
		assert.Equal(t, tt.title, e.Title, tt.in)
		assert.Equal(t, tt.by, e.By, tt.in)
		assert.Equal(t, tt.format, e.Format, tt.in)
	}
}

func TestEventKeepsUnknownFields(t *testing.T) {
	in := `{"t":"2026-01-02T03:04:05Z","tx":7,"op":"put","item":{"id":"abc","x_new":[1,{"a":"b"}]},"x_top":true}`
	var e Event
	require.NoError(t, json.Unmarshal([]byte(in), &e))
	b, err := json.Marshal(e)
	require.NoError(t, err)
	assert.JSONEq(t, in, string(b))

	e2, err := e.WithTx(42)
	require.NoError(t, err)
	b, err = json.Marshal(e2)
	require.NoError(t, err)
	assert.JSONEq(t, `{"t":"2026-01-02T03:04:05Z","tx":42,"op":"put","item":{"id":"abc","x_new":[1,{"a":"b"}]},"x_top":true}`, string(b))
	assert.Equal(t, "abc", e2.ItemID, "the envelope survives WithTx")

	it, err := e.Item()
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"abc","x_new":[1,{"a":"b"}]}`, string(it))

	var del Event
	require.NoError(t, json.Unmarshal([]byte(`{"op":"del","id":"abc"}`), &del))
	_, err = del.Item()
	assert.Error(t, err)
}

func TestEventRoundTrip(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	te := todo.Event{Time: at, Op: todo.OpPut, By: "me", Item: &todo.Item{ID: "abc", Title: "hello", State: todo.Next, Created: at}}
	evs, err := NewEvents([]todo.Event{te})
	require.NoError(t, err)
	require.Len(t, evs, 1)
	assert.Equal(t, "abc", evs[0].ItemID)
	got, err := evs[0].Decode()
	require.NoError(t, err)
	assert.Equal(t, te, got)
	assert.Equal(t, []string{"abc"}, TouchedIDs(append(evs, evs...)))
}

// TestClientEscapesIDsOnce checks that context IDs reach the server
// escaped once, whatever characters a store chose for them.
func TestClientEscapesIDsOnce(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.EscapedPath()+"?"+r.URL.RawQuery)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := &Client{API: srv.URL + "/v1/"}
	ctx := context.Background()
	_, err := c.Context(ctx, "a b")
	require.NoError(t, err)
	_, err = c.Context(ctx, "team/alpha")
	require.NoError(t, err)
	_, err = c.Read(ctx, "a b", 7, 0, 0)
	require.NoError(t, err)
	require.Len(t, got, 3)
	assert.Equal(t, "/v1/contexts/a%20b?", got[0])
	assert.Equal(t, "/v1/contexts/team%2Falpha?", got[1])
	assert.Regexp(t, `^/v1/contexts/a%20b/tx\?after=7`, got[2])
}
