package main

import "testing"

func TestAnyNtfySpellingThatReachesThePublicRelayIsPublic(t *testing.T) {
	for server, want := range map[string]bool{
		"https://ntfy.sh":                     true,
		"https://ntfy.sh.":                    true,
		"https://NTFY.SH./x":                  true,
		"https://a.ntfy.sh.":                  true,
		"https://a.ntfy.sh..":                 true,
		"https://ntfy\u3002sh":                true,
		"https://\uff4e\uff54\uff46\uff59.sh": true,
		"https://ntfy.sh\u3002":               true,
		"https://ntfy.example.org":            false,
		"https://ntfy.example.org.":           false,
		"https://notntfy.sh.example.org":      false,
	} {
		got, err := publicNtfy(server)
		if err != nil || got != want {
			t.Errorf("publicNtfy(%q) = %v, %v; want %v", server, got, err, want)
		}
	}
}
