package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/relloyd/todotil/remote"
)

// TestAPIRoutesMatchDiscovery checks that the routes are served where
// discovery says the API is, whatever form the configured URL takes.
func TestAPIRoutesMatchDiscovery(t *testing.T) {
	tests := []struct{ api, want string }{
		{"", "http://example.com/v1/"},
		{"https://todo.example.com", "https://todo.example.com/v1/"},
		{"https://todo.example.com/", "https://todo.example.com/"},
		{"https://todo.example.com/todo", "https://todo.example.com/todo/"},
		{"https://todo.example.com/todo/v1/", "https://todo.example.com/todo/v1/"},
	}
	for _, tt := range tests {
		t.Run(tt.api, func(t *testing.T) {
			s := New(Config{API: tt.api, Auth: oneToken("t")})
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com"+remote.WellKnownPath, nil))
			require.Equal(t, http.StatusOK, rec.Code)
			var d remote.Discovery
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &d))
			assert.Equal(t, tt.want, d.API)

			u, err := url.Parse(d.API)
			require.NoError(t, err)
			rec = httptest.NewRecorder()
			s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com"+u.Path+"whoami", nil))
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "whoami is routed under %s", u.Path)
		})
	}
}
