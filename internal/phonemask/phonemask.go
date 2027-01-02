// Package phonemask masks account numbers on copies of alerts sent to phones
// (ADR 0028, docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
package phonemask

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/accountid"
	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// Redact returns a copy for ntfy or Pushover, masking account numbers in
// the title, body, public body and account, including whole tokens after Go
// escapes. The configured IDs come from the journal when available
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
// A key carrying a detected number is replaced whole, even in the text, since
// part of a key names nothing. The caller keeps the original key for deliveries,
// repeats, receipts and acknowledgement on the server.
func Redact(a report.Alert, configured ...string) report.Alert {
	// AccountID can also name a host or an instance, even one with digits.
	// Only add it to the known numbers if internal/accountid recognises it.
	// The shape is read upper-cased, so an account written in lower case is
	// still masked (fail closed).
	accounts := configured
	if accountid.Is(asciiUpper(a.AccountID)) {
		accounts = append([]string{a.AccountID}, configured...)
	}
	// Only a failed unit's own, well-formed key keeps its invocation ID
	// readable, and only where the key is written whole (unitFailedKey).
	trusted := ""
	if a.Kind == report.KindUnitFailed && unitFailedKey.MatchString(a.Key) {
		trusted = a.Key
	}
	mask := func(text string) string {
		return redactSpans(text, accountSpans(text, accounts, trusted))
	}
	field := mask
	if a.Key != "" && mask(a.Key) != a.Key {
		key := a.Key
		trusted = ""
		// Check both readings so a key cannot split a run already
		// masked beside an account (docs/manual/alerts-and-dashboard.md,
		// "Account numbers on the phone").
		field = func(text string) string {
			found := false
			if len(key) <= len(text) {
				matchAccountLiteral(text, key, func(_, _ int) { found = true })
			}
			if !found {
				return mask(text)
			}
			ends := accountSpans(text, accounts, "", key)
			for start, end := range accountSpans(text, accounts, "") {
				ends[start] = max(ends[start], end)
			}
			return redactSpans(text, ends)
		}
		a.Key = report.Redacted
	}
	a.Title = field(a.Title)
	a.Body = field(a.Body)
	a.PublicBody = field(a.PublicBody)
	a.AccountID = field(a.AccountID)
	return a
}

// escapedToken includes the backslash so a Go escape can be separated
// from the account number immediately after it
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
var escapedToken = regexp.MustCompile(`\\[A-Za-z0-9]+`)

// adjacencyAnchor identifies the paper and long live matches that trigger
// the wider masking of neighbouring runs (recordAccountsBesideSpans).
// Keep that sweep separate from foldedPhoneAccounts, which masks every
// account shape, including shorter live IDs (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone").
var adjacencyAnchor = regexp.MustCompile(`D[UF][0-9A-Z]*\d[0-9A-Z]*|U\d{7,}`)

const (
	// The mask exempts canonical, bounded version numbers only
	// (docs/manual/operator.md, "Checking the switch").
	versionNumber = `(?:0|[1-9]\d{0,8})`
	versionTriple = versionNumber + `\.` + versionNumber + `\.` + versionNumber

	dateTime      = `\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d`
	foldedAccount = `(?:[Dd][UuFf][A-Za-z]*\d[A-Za-z0-9]*|[Uu]\d{7,})`
)

// An account needs at least five bytes. Read a run of backslashes both
// literally and as a possible escape before the next word
// (docs/manual/operator.md, "Checking the switch").
var (
	accountWord       = regexp.MustCompile(`\\*[A-Za-z0-9]{5,}`)
	foldedPrefix      = regexp.MustCompile("^" + foldedAccount)
	foldedAfterEscape = regexp.MustCompile(foldedAccount + `$|u\d{7,}`)
	lowerHex          = regexp.MustCompile(`^[0-9a-f]+$`)
	// dirtyBuild is the stamp scripts/build-stamp.sh prints for a dirty tree,
	// up to its 12-hex tree fingerprint: git describe output (a bare commit,
	// a vMAJOR.MINOR.PATCH release tag, or such a tag, a commit count and g
	// and the commit; docs/manual/server.md, "Tagging a release"), then
	// "-dirty-", after "build " and an optional opening quote, as the replay
	// report and the engine's build errors print it. The mask requires
	// no leading zeros, a positive commit count and at most nine digits
	// per number, so the whole stamp fits well inside the
	// 128-byte window and "^" can never match where the window was cut. A
	// tag in any other form is not exempt, so its fingerprint is masked if
	// it looks like an account (fail closed).
	dirtyBuild = regexp.MustCompile(`(?:^|[^A-Za-z0-9])build "?(?:[0-9a-f]{7,40}|v` + versionTriple + `(?:-[1-9]\d{0,8}-g[0-9a-f]{7,40})?)-dirty-$`)
	// Only a live strategy ID and its rules version introduce a commit
	// after "+" (ADR 0016, ADR 0029).
	strategyBuild = regexp.MustCompile(`(?:^|[^A-Za-z0-9._/+-])(?:boost|momentum)/` + versionTriple + `\+$`)
	// Only the delivery key allows fractional seconds. The engine formats
	// a first run's start to the second before its payload hash (ADR 0027).
	deliveryKey      = regexp.MustCompile(`(?:^|[^A-Za-z0-9])incomplete-read:[a-z][a-z0-9-]{0,31}:(` + dateTime + `(?:\.\d{1,6})?Z):delivery:$`)
	firstRunApproval = regexp.MustCompile(`(?:^|[^A-Za-z0-9])operator-run-approved:first-run:(` + dateTime + `Z):$`)
	// unitFailedKey is the whole key of a failed unit's alert whose run
	// systemd named (internal/report.UnitFailedKey): "unit-failed:", the name
	// of a trading unit the reporter watches, "/" and systemd's invocation ID,
	// 32 lower-case hex digits. The unit names are exactly those the
	// reporter accepts (docs/manual/server.md, "A failed unit"): the engine,
	// an adapter, a Gateway, a reporter, a data job or a Flex reader of one
	// account, or a shared unit. A key named by the time of the page instead
	// does not match, so its time is checked like any other text.
	unitFailedKey = regexp.MustCompile(`^unit-failed:ti-(?:(?:engine@|adapter-|adapter@|gateway@|reporter@|data@|flex@)[a-z0-9][a-z0-9-]*|data|gateway|gateway-guard|memory|cpu-steal|network-watchdog)\.service/[0-9a-f]{32}$`)
)

// isInboxTime accepts only real UTC timestamps in the fixed-width layout
// of internal/operator.Record.FileName (docs/manual/operator.md, "Checking the switch").
func isInboxTime(word string) bool {
	const layout = "20060102T150405Z"
	if len(word) != len(layout) {
		return false
	}
	_, err := time.Parse(layout, word)
	return err == nil
}

// hasUTCTime requires a real UTC time in the prefix's first capture.
// Impossible times leave the following value masked (fail closed,
// docs/manual/operator.md, "Checking the switch").
func hasUTCTime(prefix *regexp.Regexp, context string) bool {
	m := prefix.FindStringSubmatch(context)
	if m == nil {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, m[1])
	return err == nil
}

// A possible escape must not consume the first letter of a service label,
// even after doubled backslashes (docs/manual/operator.md, "Checking the switch").
func startsWithEscape(s string) bool {
	return strings.HasPrefix(s, `\`) && parsedEscapeEnd(s) > 0
}

// afterLabel requires a complete label on a word boundary, allowing a
// preceding Go escape (docs/manual/operator.md, "Checking the switch").
func afterLabel(before, label string) bool {
	prefix, ok := strings.CutSuffix(before, label)
	if !ok || prefix == "" {
		return ok
	}
	if !isWordByte(prefix[len(prefix)-1]) {
		return !startsWithEscape(before[len(prefix)-1:])
	}
	// Accept only a single escape before a label. A pair of
	// backslashes can leave the label inside a longer word.
	i := len(prefix) - 1
	for i >= 0 && isWordByte(prefix[i]) {
		i--
	}
	return i >= 0 && prefix[i] == '\\' && (i == 0 || prefix[i-1] != '\\') &&
		parsedEscapeEnd(prefix[i:]) == len(prefix)-i
}

// shortBuild recognises a labelled abbreviated commit
// (docs/manual/operator.md, "Checking the switch").
func shortBuild(before, word string) bool {
	return len(word) >= 7 && len(word) <= 11 && lowerHex.MatchString(word) && afterLabel(before, "build ")
}

// serviceLiteral recognises the inbox timestamp and the service's labelled
// hex formats (docs/manual/operator.md, "Checking the switch"). Length alone
// cannot distinguish a digest from a DF account, which has no upper bound.
func serviceLiteral(before, word string) bool {
	if !lowerHex.MatchString(word) {
		return isInboxTime(word)
	}
	// All complete prefixes fit in 128 bytes. Bound the search so repeated
	// hex words never rescan the whole line.
	context := before[max(0, len(before)-128):]
	afterBuild := func(pattern *regexp.Regexp) bool {
		// Both patterns include the delimiter immediately before the label.
		match := pattern.FindString(context)
		return match != "" && !startsWithEscape(match)
	}
	switch len(word) {
	case 12:
		return afterBuild(dirtyBuild)
	case 16:
		return hasUTCTime(deliveryKey, context)
	case 24:
		return afterLabel(before, "tw-")
	case 40:
		return afterLabel(before, "build ") || afterBuild(strategyBuild)
	case 64:
		return afterLabel(before, "sha256:") || hasUTCTime(firstRunApproval, context)
	}
	// Short commits can be the same length as an account. Check the entire
	// value in upper case, even when the folded prefix would miss it.
	return shortBuild(before, word) && !accountid.Is(asciiUpper(word))
}

// ReplaceInWords masks service account shapes on the original bytes, after
// whole tokens and escape tails have been masked (docs/manual/operator.md,
// "Checking the switch"). The phone's in-word rule stays separate (ADR 0028).
func ReplaceInWords(text string, repl func(string) string) string {
	var ends []int
	record := func(start, end int) {
		if ends == nil {
			ends = make([]int, len(text))
		}
		ends[start] = max(ends[start], end)
	}
	for _, loc := range accountWord.FindAllStringIndex(text, -1) {
		token := text[loc[0]:loc[1]]
		if !strings.ContainsAny(token, "0123456789") {
			continue
		}
		word := strings.TrimLeft(token, `\`)
		start := loc[1] - len(word)
		if start > loc[0] {
			// A literal inbox date can start with an octal escape.
			// Keep its time intact on both readings (internal/operator.Record.FileName).
			if isInboxTime(word) {
				continue
			}
			if cut := parsedEscapeEnd(text[start-1 : loc[1]]); cut > 0 {
				tail := start + cut - 1
				// Even before an exempt timestamp, an account on the
				// literal reading can start inside the escape (such as \xDF).
				if isInboxTime(text[tail:loc[1]]) {
					serviceAccounts(word, start, func(i, j int) {
						if i < tail {
							record(i, j)
						}
					})
					continue
				}
				serviceAccounts(word, start, record)
				start = tail
				word = text[tail:loc[1]]
			} else if id := foldedAfterEscape.FindString(word[1:]); id != "" && accountid.Is(asciiUpper(id)) {
				// A malformed escape has no reliable end. Mask the run for
				// an account tail or a lower-case live ID followed by prose.
				// Embedded capitals already have boundaries in serviceAccounts.
				record(start, loc[1])
				continue
			}
		}
		before := text[:start]
		if len(word) < 5 || serviceLiteral(before, word) {
			continue
		}
		if shortBuild(before, word) {
			record(start, loc[1])
			continue
		}
		serviceAccounts(word, start, record)
	}
	return replaceSpans(text, ends, repl)
}

// serviceAccounts records folded prefixes and all upper-case account spans
// at their original offsets (docs/manual/operator.md, "Checking the switch").
func serviceAccounts(word string, start int, record func(int, int)) {
	// A complete upper-case ID followed only by lower-case prose
	// already has an ending. Otherwise a mixed paper ID can end in
	// letters too, and repl must see them in their original case.
	if id := foldedPrefix.FindString(word); id != "" &&
		!accountid.Is(strings.TrimRight(id, "abcdefghijklmnopqrstuvwxyz")) && accountid.Is(asciiUpper(id)) {
		record(start, start+len(id))
	}
	if strings.ContainsAny(word, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
		accountsInWord(word, start, record)
	}
}

// accountsInWord treats every byte offset as a possible account boundary.
// Bounded covers every shape accepted by accountid.Is in one linear pass,
// including overlapping accounts (alerts-and-dashboard.md, "Account
// numbers on the phone" and operator.md, "Checking the switch").
func accountsInWord(word string, start int, record func(int, int)) {
	edge := append(make([]bool, len(word)), true)
	for i := range edge {
		edge[i] = true
	}
	accountid.Bounded(word, edge, func(i, j int) { record(start+i, start+j) })
}

// matchAccountLiteral reports every occurrence of a nonempty account ID or
// key, including overlaps (docs/manual/alerts-and-dashboard.md, "Account
// numbers on the phone"). KMP retains the longest matching prefix after each
// match so even a repetitive delivery ID takes linear time.
func matchAccountLiteral(text, id string, match func(start, end int)) {
	prefix := make([]int, len(id))
	advance := func(matched int, b byte) int {
		for matched > 0 && id[matched] != b {
			matched = prefix[matched-1]
		}
		if id[matched] == b {
			matched++
		}
		return matched
	}
	for i := 1; i < len(id); i++ {
		prefix[i] = advance(prefix[i-1], id[i])
	}
	matched := 0
	for i := 0; i < len(text); i++ {
		matched = advance(matched, text[i])
		if matched == len(id) {
			match(i+1-len(id), i+1)
			matched = prefix[matched-1]
		}
	}
}

// spanFiller stands in for a masked span while later passes read the text,
// keeping every offset: it is not a letter or digit, so like the redaction
// marker it ends a token and starts no account match.
const spanFiller byte = 0

// accountSpans indexes, by start offset, every span of text the phone copy
// masks, in the order the manual gives (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid): whole-token account
// numbers, then the account-shaped tail of each Go escape, then paper and
// live numbers inside words (accountPasses). The passes read the original
// text, so an account that sticks out past an extra literal, such as a
// redacted key, is still seen whole. When there are extra literals they read
// the text a second time with every literal occurrence blanked, so each
// occurrence also ends a word, as the redaction marker would, and an account
// written right against it is masked. Every occurrence of each extra literal
// is found in the original text, and every occurrence of each configured
// account in the text read with ASCII letters upper-cased (same offsets), so
// a configured account is masked in either case; a configured ID that is not
// account-shaped is masked only as a whole word, where masked spans and
// literal occurrences also end words. Each
// literal occurrence's start, end and every offset inside it are also word
// edges independently of the other occurrences: an account between any two
// edges, a parsed escape's end or ordinary word boundaries is masked
// (accountid.Bounded), so one that starts anywhere inside one occurrence and
// ends at the next is read whole. Strictly overlapping
// spans merge into one redaction, so none cuts another short; key
// occurrences that only touch stay separate redactions.
// Mask runs with account-shaped tails beside spans before adding folded
// matches. Return nil for no match. Blanking, the bounded pass,
// recordAccountsBesideSpans, foldedPhoneAccounts and merging are each
// linear in the length of the text.
// When aliases are configured, check their boundaries twice, before the
// adjacency sweep and after folding. Each check is linear per alias.
//
// trusted, when not empty, is the alert's own failed-unit key
// (unitFailedKey): the invocation ID ending each whole-word occurrence of it
// (trustedInvocations) skips the case-insensitive pass (foldedPhoneAccounts).
func accountSpans(text string, accounts []string, trusted string, extra ...string) []int {
	// Index by byte offset to merge in linear time even when a literal
	// matches at every position. Only the longest match at each start matters.
	var ends []int
	record := func(start, end int) {
		if ends == nil {
			ends = make([]int, len(text))
		}
		ends[start] = max(ends[start], end)
	}
	accountPasses([]byte(text), record)
	// Literal occurrences can overlap, so they are blanked by one sweep of
	// a running count of the occurrences covering each byte. Starts and ends
	// are counted apart so an occurrence that only touches another closes its
	// group before the next opens ("Account numbers on the phone").
	if len(extra) > 0 {
		opens := make([]int, len(text)+1)
		closes := make([]int, len(text)+1)
		edge := wordEdges(text)
		for _, literal := range extra {
			if literal != "" && len(literal) <= len(text) {
				matchAccountLiteral(text, literal, func(start, end int) {
					record(start, end)
					opens[start]++
					closes[end]++
					edge[start], edge[end] = true, true
				})
			}
		}
		bounded := []byte(text)
		covered := make([]bool, len(text))
		start, overlap := 0, false
		for i, open := 0, 0; i <= len(text); i++ {
			if open -= closes[i]; open == 0 && overlap {
				// Strictly overlapping keys hide internal word boundaries.
				// Include both adjoining runs in the union, stopping at any
				// other key, even one that only touches it, so each gap is
				// scanned at most twice ("Account numbers on the phone").
				for start > 0 && !covered[start-1] && isWordByte(text[start-1]) {
					start--
				}
				end := i
				for end < len(text) && opens[end] == 0 && isWordByte(text[end]) {
					end++
				}
				record(start, end)
				overlap = false
			}
			if open == 0 {
				start = i
			}
			if open += opens[i]; open > 0 {
				bounded[i] = spanFiller
				covered[i] = true
				overlap = overlap || open > 1
			}
		}
		// Every byte inside an occurrence is masked anyway, so an account may
		// start or end at any of them, word edge or not, and still not cut
		// the redaction short ("Account numbers on the phone").
		for i, inside := range covered {
			edge[i] = edge[i] || inside
		}
		accountid.Bounded(text, edge, record)
		accountPasses(bounded, record)
	}
	// The text is searched upper-cased byte by byte, so a known account
	// quoted in either case is masked (fail closed). ASCII upper-casing keeps
	// every byte offset; strings.ToUpper can change the length of non-ASCII
	// text and so must not be used here.
	upperText := asciiUpper(text)
	var aliases []string
	for _, id := range accounts {
		// A configured ID with the shape of a broker account number is
		// masked wherever it appears, inside words too. Any other configured
		// ID holding a digit (a dry-run alias) is masked only as a whole
		// word, below, so figures and names that merely contain its digits
		// stay readable (docs/manual/alerts-and-dashboard.md, "Account
		// numbers on the phone"). The shape is read upper-cased, so an
		// account configured in lower case is still masked (fail closed).
		if len(id) > len(text) || !strings.ContainsAny(id, "0123456789") {
			continue
		}
		upperID := asciiUpper(id)
		if !accountid.Is(upperID) {
			aliases = append(aliases, upperID)
			continue
		}
		matchAccountLiteral(upperText, upperID, record)
	}
	recordAliases := func() {
		if len(aliases) == 0 {
			return
		}
		// An alias's word edges are the ones every pass uses (wordEdges,
		// including the end of a parsed Go escape), plus the start, end and
		// every offset inside each extra literal occurrence and each span
		// already masked, since each ends a word as the redaction marker
		// would ("Account numbers on the phone"). A running count of
		// covering spans keeps this linear even when a literal matches at
		// every position.
		edge := wordEdges(text)
		delta := make([]int, len(text)+2)
		cover := func(start, end int) {
			delta[start]++
			delta[end+1]--
		}
		for _, literal := range extra {
			if literal != "" && len(literal) <= len(text) {
				matchAccountLiteral(text, literal, cover)
			}
		}
		for start, end := range ends {
			if end > start {
				cover(start, end)
			}
		}
		for i, open := 0, 0; i <= len(text); i++ {
			if open += delta[i]; open > 0 {
				edge[i] = true
			}
		}
		for _, upperID := range aliases {
			matchAccountLiteral(upperText, upperID, func(start, end int) {
				if edge[start] && edge[end] {
					record(start, end)
				}
			})
		}
	}
	// A folded match or an alias it bounds can split a run that the
	// adjacency sweep must mask in full ("Account numbers on the phone").
	recordAliases()
	if ends != nil {
		recordAccountsBesideSpans(text, ends, record)
	}
	foldedPhoneAccounts(upperText, trustedInvocations(text, trusted), record)
	recordAliases()
	return ends
}

// foldedPhoneAccounts checks every account shape, even in escapes and
// digests (ADR 0028, alerts-and-dashboard.md, "Account numbers on the phone").
// The caller folds ASCII only so the offsets still index the original text.
// It skips only a word that is exactly one span of exempt (start to end);
// the exact upper-case passes and the configured accounts still read it
// (fail closed).
func foldedPhoneAccounts(upper string, exempt map[int]int, record func(int, int)) {
	for _, loc := range accountWord.FindAllStringIndex(upper, -1) {
		word := upper[loc[0]:loc[1]]
		if strings.ContainsAny(word, "0123456789") && exempt[loc[0]] != loc[1] {
			accountsInWord(word, loc[0], record)
		}
	}
}

// trustedInvocations returns, by start offset, the end of the invocation ID
// in each occurrence in text of key, the alert's own failed-unit key
// (unitFailedKey). systemd draws that ID at random, so its folded reading
// often holds an account shape though it is no account data
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
// The key's "/" ends the word before the ID. An occurrence with an ASCII
// letter, digit or backslash just before or just after it is a longer word
// and is not exempt (fail closed): an escape such as \n before the key ends
// in a letter, and one after it starts with a backslash.
func trustedInvocations(text, key string) map[int]int {
	if key == "" || len(key) > len(text) {
		return nil
	}
	exempt := map[int]int{}
	matchAccountLiteral(text, key, func(start, end int) {
		before := start == 0 || !isWordByte(text[start-1]) && text[start-1] != '\\'
		if before && (end == len(text) || !isWordByte(text[end]) && text[end] != '\\') {
			exempt[end-32] = end
		}
	})
	return exempt
}

// asciiUpper upper-cases ASCII letters only, so the result has the same
// length and byte offsets as s (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone").
func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'a' <= c && c <= 'z' {
			b[i] = c - ('a' - 'A')
		}
	}
	return string(b)
}

// recordAccountsBesideSpans masks a run of letters, digits and backslashes
// touching a redaction if any part between backslashes ends in an account
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone",
// internal/accountid). Taking the whole run covers even malformed escapes
// and leaves no new word beside the marker, so one linear sweep is enough.
func recordAccountsBesideSpans(text string, ends []int, record func(start, end int)) {
	covered := make([]bool, len(text))
	for i, reach := 0, 0; i < len(text); i++ {
		reach = max(reach, ends[i])
		covered[i] = i < reach
	}
	inRun := func(i int) bool { return !covered[i] && (isWordByte(text[i]) || text[i] == '\\') }
	for i := 0; i < len(text); {
		if !inRun(i) {
			i++
			continue
		}
		start := i
		for i < len(text) && inRun(i) {
			i++
		}
		touches := start > 0 && covered[start-1] || i < len(text) && covered[i]
		if !touches {
			continue
		}
		for part := range strings.SplitSeq(text[start:i], "\\") {
			if accountid.FirstSuffix(part, 0) >= 0 {
				record(start, i)
				break
			}
		}
	}
}

// wordEdges marks, for each offset 0 to len(text), whether a word starts or
// ends there: the ends of text, a letter or digit beside any other byte, and
// the end of each parsed Go escape (internal/accountid;
// docs/manual/alerts-and-dashboard.md, "Account numbers on the phone").
func wordEdges(text string) []bool {
	edge := make([]bool, len(text)+1)
	for i := range edge {
		edge[i] = i == 0 || i == len(text) || !isWordByte(text[i-1]) || !isWordByte(text[i])
	}
	for _, loc := range escapedToken.FindAllStringIndex(text, -1) {
		if end := parsedEscapeEnd(text[loc[0]:loc[1]]); end > 0 {
			edge[loc[0]+end] = true
		}
	}
	return edge
}

// parsedEscapeEnd returns the length of the Go escape strconv parses at the
// start of token, a backslash and the run of letters and digits after it, or
// -1 when it cannot be parsed.
func parsedEscapeEnd(token string) int {
	if _, _, tail, err := strconv.UnquoteChar(token, 0); err == nil {
		return len(token) - len(tail)
	}
	return -1
}

// isWordByte reports whether c is an ASCII letter or digit, the bytes that
// make one token (internal/accountid).
func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

// accountPasses records the whole-token, escape-tail and in-word account
// spans of seen, blanking it in place as it goes: each pass reads seen with
// the earlier passes' spans blanked, so no in-word match starts inside an
// escape tail already masked. A parsed escape's own bytes are not part of an
// in-word account: a match starting inside one is masked from the escape's
// end, unless the bytes cut off hold a digit, which then stay masked, failing
// closed (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone";
// internal/accountid). Whole tokens are disjoint, and so are escapes, so the
// blanking is linear.
func accountPasses(seen []byte, record func(start, end int)) {
	blank := func(start, end int) {
		record(start, end)
		for i := start; i < end; i++ {
			seen[i] = spanFiller
		}
	}
	for _, loc := range accountid.Index(string(seen)) {
		blank(loc[0], loc[1])
	}
	// escapeEnd[i], when above i, is the end of the parsed escape holding byte i.
	var escapeEnd []int
	for _, loc := range escapedToken.FindAllIndex(seen, -1) {
		token := string(seen[loc[0]:loc[1]])
		if end := parsedEscapeEnd(token); end > 0 {
			if escapeEnd == nil {
				escapeEnd = make([]int, len(seen))
			}
			for i := loc[0]; i < loc[0]+end; i++ {
				escapeEnd[i] = loc[0] + end
			}
		}
		if cut := escapedAccountTail(token); cut >= 0 {
			blank(loc[0]+cut, loc[1])
		}
	}
	for _, loc := range adjacencyAnchor.FindAllIndex(seen, -1) {
		if !accountid.Is(string(seen[loc[0]:loc[1]])) {
			continue
		}
		start := loc[0]
		if start < len(escapeEnd) && escapeEnd[start] > start && escapeEnd[start] < loc[1] &&
			!bytes.ContainsAny(seen[start:escapeEnd[start]], "0123456789") {
			start = escapeEnd[start]
		}
		record(start, loc[1])
	}
}

// escapedAccountTail returns the offset in token, a backslash and the run of
// letters and digits after it, where its account-shaped tail starts, or -1
// (docs/manual/alerts-and-dashboard.md, "Account numbers on the phone",
// internal/accountid). A parsed Go escape ends before the tail. An escape
// strconv cannot parse (a JSON surrogate or C-style escape) fails closed. For
// any account-shaped tail, the whole run after the backslash is masked, so no
// shorter account is left beside the redaction. The tail is found in one
// pass, so a long malformed token cannot spend the service deadline.
func escapedAccountTail(token string) int {
	if end := parsedEscapeEnd(token); end > 0 {
		if accountid.Is(token[end:]) {
			return end
		}
		return -1
	}
	if accountid.FirstSuffix(token, 2) < 0 {
		return -1
	}
	return 1
}

// redactSpans replaces each merged span with one redaction, so no digit of
// an overlapping account is left (docs/manual/alerts-and-dashboard.md,
// "Account numbers on the phone"; internal/accountid). ends must come from
// accountSpans on this same, unchanged text: an index from any other text
// masks the wrong bytes.
func redactSpans(text string, ends []int) string {
	return replaceSpans(text, ends, func(string) string { return report.Redacted })
}

// replaceSpans passes each union of strictly overlapping matches to repl.
// Touching matches retain their own endings (docs/manual/operator.md,
// "Checking the switch").
func replaceSpans(text string, ends []int, repl func(string) string) string {
	if ends == nil {
		return text
	}
	var masked strings.Builder
	copied := 0
	for start, end := range ends {
		if end == 0 || start < copied {
			continue
		}
		for i := start + 1; i < end; i++ {
			end = max(end, ends[i])
		}
		masked.WriteString(text[copied:start])
		masked.WriteString(repl(text[start:end]))
		copied = end
	}
	masked.WriteString(text[copied:])
	return masked.String()
}
