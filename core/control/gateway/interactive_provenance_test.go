package gateway

import "testing"

func TestInteractiveSessionRequiresProvenance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, native, fork string
		want               bool
	}{
		{"timer persona without session", "", "", false},
		{"native coder", "native-turn", "", true},
		{"session chat", "", "chat-session", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := interactiveSession(tc.native, tc.fork); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
