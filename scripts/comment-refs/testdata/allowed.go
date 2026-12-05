//go:build linux

// Package fixture holds comments and code the comment standard allows:
// citations of ADR 0026, the manual (docs/manual/boost.md), CONTEXT.md
// terms and lessons, and ticket-like text that is not in a comment.
package fixture

import "strings"

// A hex colour such as #fff or #1a2b3c is not a ticket.
// An HTML entity such as &#39; is not a ticket.
// A URL that is not a ticket: https://github.com/rhysd/actionlint/releases/tag/v1.7.12
// The issue date is fixed by ADR 0016; issue a reconcile when the read times out.
// The channel high is the rule's (CONTEXT.md: "Entry Channel").
const css = ":root{--bg:#f2f2f7;--text:#000}" // ADR 0026

const s = "want #100, #101 and PR #3 // not a comment"

const raw = `
// PR #4 inside a raw string is not a comment
/* issue #5 either */
`

const r = '"'

const after = "x" /* ADR 0029 */ + "y // #6 is in a string"

func f() bool {
	return strings.Contains("issue 7", "#8") // the rune '"' above must not confuse the lexer
}
