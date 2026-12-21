package termtext

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLine(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "Buy milk", "Buy milk"},
		{"unicode", "café ☑ 日本", "café ☑ 日本"},
		{"tab", "a\tb", "a  b"},
		{"newline", "a\nb\r\n", "ab"},
		{"escape sequence", "\x1b[31mred\x1b[0m", "[31mred[0m"},
		{"window title", "\x1b]0;pwned\x07x", "]0;pwnedx"},
		{"del", "a\x7fb", "ab"},
		{"c1 csi", "a\u009b31mb", "a31mb"},
		{"invalid utf-8", "a\xffb", "a\ufffdb"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Line(tt.in))
		})
	}
}

func TestBlock(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"keeps newlines and tabs", "a\n\tb\n", "a\n\tb\n"},
		{"drops carriage return", "a\r\nb", "a\nb"},
		{"escape sequence", "x\x1b[2Jy", "x[2Jy"},
		{"c1", "x\u0085y", "xy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, Block(tt.in))
		})
	}
}

func TestWriterFiltersAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := NewWriter(&out)
	in := []byte("é\x1b[1m日\u009bz\n")
	// Write one byte at a time, so every multi-byte rune is split.
	for i := range in {
		n, err := w.Write(in[i : i+1])
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	}
	assert.Equal(t, "é[1m日z\n", out.String())
}

func TestEscapeJSONRoundTrips(t *testing.T) {
	v := map[string]string{"title": "a\u009b31m\x7fb\x1b", "plain": "café"}
	raw, err := json.Marshal(v)
	require.NoError(t, err)

	esc := EscapeJSON(raw)
	assert.NotContains(t, string(esc), "\u009b")
	assert.NotContains(t, string(esc), "\x7f")
	assert.Contains(t, string(esc), `\u009b`)

	var back map[string]string
	require.NoError(t, json.Unmarshal(esc, &back))
	assert.Equal(t, v, back)

	assert.Equal(t, []byte(`{"a":"b"}`), EscapeJSON([]byte(`{"a":"b"}`)))
}
