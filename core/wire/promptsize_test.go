package wire

import (
	"encoding/json"
	"testing"
)

// TestDeclaredOutputTokens pins the declared completion budget the queue's
// fit gate reserves (INV-queue-15): max_completion_tokens wins over
// max_tokens, a non-positive or absent value is no declaration.
func TestDeclaredOutputTokens(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"max_completion_tokens":300,"max_tokens":900}`, 300},
		{`{"max_tokens":900}`, 900},
		{`{"max_tokens":0}`, 0},
		{`{"max_tokens":-5}`, 0},
		{`{"messages":[]}`, 0},
		{`not json`, 0},
	} {
		if got := DeclaredOutputTokens(json.RawMessage(tc.body)); got != tc.want {
			t.Errorf("DeclaredOutputTokens(%s) = %d, want %d", tc.body, got, tc.want)
		}
	}
}
