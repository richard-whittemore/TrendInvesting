package main

import "testing"

func TestAnNtfyHostSpelledWithATrailingDotIsStillThePublicRelay(t *testing.T) {
	for server, want := range map[string]bool{
		"https://ntfy.sh":                true,
		"https://ntfy.sh.":               true,
		"https://NTFY.SH./x":             true,
		"https://a.ntfy.sh.":             true,
		"https://a.ntfy.sh..":            true,
		"https://ntfy.example.org":       false,
		"https://ntfy.example.org.":      false,
		"https://notntfy.sh.example.org": false,
	} {
		got, err := publicNtfy(server)
		if err != nil || got != want {
			t.Errorf("publicNtfy(%q) = %v, %v; want %v", server, got, err, want)
		}
	}
}
