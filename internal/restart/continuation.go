package restart

import (
	"bytes"

	"github.com/richard-whittemore/TrendInvesting/internal/event"
	"github.com/richard-whittemore/TrendInvesting/internal/journal"
)

// OfStart reports whether setAside, a log read from the quarantine folder,
// is of resumed's start: the same header and the same first committed
// entry, compared by kind and canonical envelope bytes as a resume's copy is
// checked (ADR 0027 §6). A log holding no committed entry under the same
// header counts as of the start. Only the first entry is compared, so a log
// that shares it and differs later (a fork from resumed's history) is of the
// start too (ADR 0027, "An unrecoverable log is set aside", note of
// 2026-12-26).
func OfStart(resumed, setAside journal.Recovery) bool {
	if resumed.Header != setAside.Header {
		return false
	}
	if len(resumed.Entries) == 0 || len(setAside.Entries) == 0 {
		return true
	}
	a, b := resumed.Entries[0], setAside.Entries[0]
	return a.Kind == b.Kind && bytes.Equal(event.CanonicalEnvelopeBytes(a.Envelope), event.CanonicalEnvelopeBytes(b.Envelope))
}

// ContinuesStart reports whether setAside, of resumed's start, holds
// anything beyond resumed or cannot be shown not to: it is not a committed
// prefix of resumed (it is longer, or differs at some entry), it ends in a
// clean stop's mark, a run that ended and is never assumed harmless, or it
// ends in a torn tail, which may be a group whose commit line was lost after
// it was released and which no read can tell from a crash part way through
// an Append (fail closed, AGENTS.md). Only a committed prefix ending in
// neither, resumed's equal included, holds nothing beyond it (ADR 0027, "An
// unrecoverable log is set aside", note of 2026-12-26).
func ContinuesStart(resumed, setAside journal.Recovery) bool {
	return setAside.Stopped || setAside.Torn != nil || !committedPrefixOf(setAside, resumed)
}
