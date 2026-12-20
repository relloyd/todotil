package remotelog

import (
	"context"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/internal/store"
	"github.com/relloyd/todotil/todo"
)

type countingTransport struct{ n atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

// TestRunBacksOffWhenSignedOut checks that a background reader with a
// refused token doesn't keep retrying every few seconds: each try would
// count against the server's limit on failed sign-ins.
func TestRunBacksOffWhenSignedOut(t *testing.T) {
	f := newFixture(t)
	ct := &countingTransport{}
	c := f.client("tdl_nope")
	c.HTTP = &http.Client{Transport: ct}
	l, _, err := Open(context.Background(), Options{Client: c, Context: f.cx, Mirror: filepath.Join(f.dir, "m"), Lenient: true})
	require.NoError(t, err)
	defer l.Close()
	opened := ct.n.Load()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Run(ctx); close(done) }()
	time.Sleep(2500 * time.Millisecond) // the normal pauses would retry at 1s and 3s
	cancel()
	<-done
	assert.Equal(t, int32(1), ct.n.Load()-opened, "one try, then a long pause")
	assert.ErrorIs(t, l.Status().Err, ErrSignIn)
}

// TestNoWritesWhileMirrorIsAhead checks that once the background reader
// finds the server behind this machine's copy (a restore from backup),
// writes are refused rather than built on transactions the server lost.
func TestNoWritesWhileMirrorIsAhead(t *testing.T) {
	f := newFixture(t)
	a, al := f.open("laptop", "")
	_, err := a.Add("on the server", todo.Now, "", todo.Now)
	require.NoError(t, err)

	// Another process's copy has a transaction the server doesn't.
	m, _, err := store.Open(filepath.Join(f.dir, "laptop"))
	require.NoError(t, err)
	require.NoError(t, m.Update(func([]todo.Event) ([]todo.Event, error) {
		return []todo.Event{{Op: todo.OpPut, Tx: 7, Item: &todo.Item{ID: "ghost", Title: "lost by the server", State: todo.Now}}}, nil
	}))
	require.NoError(t, m.Close())
	_, err = a.Sync()
	require.NoError(t, err)
	require.Len(t, a.Board().All(), 2)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go al.Run(ctx)
	require.Eventually(t, func() bool { return !al.Status().Online }, 3*time.Second, 20*time.Millisecond)
	assert.ErrorIs(t, al.Status().Err, errMirrorAhead)

	_, err = a.Add("built on the lost one", todo.Now, "", todo.Now)
	assert.ErrorIs(t, err, errMirrorAhead)
	rc, err := f.client(f.token).Context(context.Background(), f.cx)
	require.NoError(t, err)
	assert.Equal(t, uint64(1), rc.Head, "nothing was sent")
}
