package remote

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/relloyd/todotil/todo"
)

// Event is one event as the protocol carries it: the envelope fields a server
// reads, plus the event's JSON kept whole. A server never decodes the item,
// so fields from a client format newer than the server's own build survive
// storage untouched. Clients turn events into [todo.Event] with [Event.Decode]
// and back with [NewEvent].
type Event struct {
	Op todo.Op
	// ItemID is item.id for a put and id for a del.
	ItemID string
	// URL and Title are a link's.
	URL, Title string
	// By is the actor the client named; servers don't check it.
	By string
	// Format is v on a meta event (only seen in imports).
	Format int
	raw    json.RawMessage
}

type envelope struct {
	Op    todo.Op `json:"op"`
	ID    string  `json:"id"`
	URL   string  `json:"url"`
	Title string  `json:"title"`
	By    string  `json:"by"`
	V     int     `json:"v"`
	Item  *struct {
		ID string `json:"id"`
	} `json:"item"`
}

// UnmarshalJSON reads the envelope and keeps a copy of the whole event.
func (e *Event) UnmarshalJSON(b []byte) error {
	var env envelope
	if err := json.Unmarshal(b, &env); err != nil {
		return err
	}
	*e = Event{Op: env.Op, URL: env.URL, Title: env.Title, By: env.By, Format: env.V, raw: bytes.Clone(b)}
	switch {
	case env.Op == todo.OpPut && env.Item != nil:
		e.ItemID = env.Item.ID
	case env.Op == todo.OpDel:
		e.ItemID = env.ID
	}
	return nil
}

// MarshalJSON writes the event as it arrived.
func (e Event) MarshalJSON() ([]byte, error) {
	if e.raw == nil {
		return []byte("null"), nil
	}
	return e.raw, nil
}

// NewEvent encodes a todotil event for sending.
func NewEvent(te todo.Event) (Event, error) {
	b, err := json.Marshal(te)
	if err != nil {
		return Event{}, err
	}
	var e Event
	return e, e.UnmarshalJSON(b)
}

// NewEvents encodes todotil events for sending.
func NewEvents(tes []todo.Event) ([]Event, error) {
	out := make([]Event, len(tes))
	for i, te := range tes {
		e, err := NewEvent(te)
		if err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}

// Decode turns the event into a todotil event. Item fields this build doesn't
// know are dropped, which is why a client refuses contexts in a newer format.
func (e Event) Decode() (todo.Event, error) {
	var te todo.Event
	err := json.Unmarshal(e.raw, &te)
	return te, err
}

// WithTx returns the event with its tx field set to seq, every other byte of
// the item kept as it was.
func (e Event) WithTx(seq uint64) (Event, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(e.raw, &m); err != nil {
		return Event{}, err
	}
	m["tx"] = json.RawMessage(strconv.FormatUint(seq, 10))
	b, err := json.Marshal(m)
	if err != nil {
		return Event{}, err
	}
	out := e
	out.raw = b
	return out, nil
}

// Item returns the raw JSON of a put's item.
func (e Event) Item() (json.RawMessage, error) {
	var v struct {
		Item json.RawMessage `json:"item"`
	}
	if err := json.Unmarshal(e.raw, &v); err != nil {
		return nil, err
	}
	if v.Item == nil {
		return nil, fmt.Errorf("%s event has no item", e.Op)
	}
	return v.Item, nil
}
