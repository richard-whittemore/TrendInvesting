package journalquery

import (
	"testing"
	"time"
)

// observedAccount must return, never spin, on a payload it cannot read: an
// unreadable account is unknown (docs/manual/journal-query.md, "Refused
// reports"; ADR 0015, fail closed).
func TestObservedAccountOfAnUnreadablePayloadIsUnknown(t *testing.T) {
	for name, payload := range map[string]string{
		"truncated object":  `{"account_id":"DU7654321"`,
		"bad key token":     `{"account_id":"DU7654321",:1}`,
		"bad value":         `{"account_id":"DU7654321","cash":}`,
		"bad account value": `{"account_id":DU7654321}`,
		"empty":             ``,
		"closed as a list":  `{"account_id":"DU7654321"]`,
	} {
		t.Run(name, func(t *testing.T) {
			got := make(chan string, 1)
			go func() { got <- observedAccount([]byte(payload)) }()
			select {
			case account := <-got:
				if account != "" {
					t.Errorf("observedAccount(%q) = %q, want unknown", payload, account)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("observedAccount(%q) did not return", payload)
			}
		})
	}
}
