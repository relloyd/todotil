// Package termtext makes text from the board safe to print on a terminal.
//
// Titles, bodies, notes, agent names and link titles can come from another
// machine, an agent, a web page or a server. A control character in them
// (ESC above all, which starts a terminal escape sequence) could move the
// cursor, rewrite what is on screen, set the window title or worse, so
// everything todotil prints from the board passes through here first. The
// stored data is never changed: only what reaches the terminal is.
package termtext

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"unicode/utf8"
)

// control reports whether r is a C0 or C1 control character or DEL.
func control(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f)
}

// Line returns s for a single line of output: tabs become two spaces and
// every other control character, newlines included, is dropped. Invalid
// UTF-8 becomes U+FFFD.
func Line(s string) string {
	s = strings.ReplaceAll(s, "\t", "  ")
	return strings.Map(func(r rune) rune {
		if control(r) {
			return -1
		}
		return r
	}, s)
}

// Block returns s for several lines of output: newlines and tabs stay, and
// every other control character is dropped. Invalid UTF-8 becomes U+FFFD.
func Block(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && control(r) {
			return -1
		}
		return r
	}, s)
}

// Writer filters everything written to it through Block. A rune split
// across two writes is held back until the rest arrives; one still
// unfinished when the stream ends is dropped (it was never valid). It is
// safe for concurrent use, since a server's handlers log through it.
type Writer struct {
	mu   sync.Mutex
	w    io.Writer
	tail []byte // the start of a rune the last write cut off
}

// NewWriter returns a Writer that writes to w.
func NewWriter(w io.Writer) *Writer {
	return &Writer{w: w}
}

// Write filters p and writes it. It reports len(p) on success, as the
// filtered bytes are fewer by design.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	buf := p
	if len(w.tail) > 0 {
		buf = make([]byte, 0, len(w.tail)+len(p))
		buf = append(buf, w.tail...)
		buf = append(buf, p...)
		w.tail = nil
	}
	// Hold back an incomplete rune at the end, unless it can never complete.
	if cut := incompleteTail(buf); cut > 0 {
		w.tail = append([]byte(nil), buf[len(buf)-cut:]...)
		buf = buf[:len(buf)-cut]
	}
	if _, err := io.WriteString(w.w, Block(string(buf))); err != nil {
		return 0, err
	}
	return len(p), nil
}

// incompleteTail returns how many bytes at the end of b start a rune that
// isn't finished yet.
func incompleteTail(b []byte) int {
	for n := 1; n < utf8.UTFMax && n <= len(b); n++ {
		c := b[len(b)-n]
		if c < 0x80 {
			return 0 // ASCII: nothing pending
		}
		if utf8.RuneStart(c) {
			if utf8.FullRune(b[len(b)-n:]) {
				return 0
			}
			return n
		}
	}
	return 0
}

// EscapeJSON rewrites DEL and the C1 control characters in encoded JSON as
// \u escapes. encoding/json escapes C0 itself but writes these as they are,
// and a terminal can act on them. The JSON decodes to the same values,
// because outside strings JSON holds only ASCII punctuation, digits,
// letters and spaces.
func EscapeJSON(b []byte) []byte {
	if !bytes.ContainsFunc(b, func(r rune) bool { return r >= 0x7f && r <= 0x9f }) {
		return b
	}
	var out bytes.Buffer
	out.Grow(len(b) + 16)
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		if r >= 0x7f && r <= 0x9f {
			fmt.Fprintf(&out, `\u%04x`, r)
		} else {
			out.Write(b[:size])
		}
		b = b[size:]
	}
	return out.Bytes()
}

// JSONWriter applies EscapeJSON to each write. It suits a json.Encoder,
// which writes each value whole in one call.
type JSONWriter struct{ W io.Writer }

// Write escapes p and writes it, reporting len(p) on success.
func (j JSONWriter) Write(p []byte) (int, error) {
	if _, err := j.W.Write(EscapeJSON(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}
