// Package fixture holds comments the comment standard refuses. Every line
// the checker must report carries the marker word in capitals.
package fixture

// Bumped to 2 for #12: Kind was added. REFUSED
const A = 1

// PR #1 REFUSED
const B = 2

/* A block comment that cites ticket #2. REFUSED
   and a second line that is fine,
   then PR 45 on the third line. REFUSED */

const C = 3

const D = "a string" // trailing comment, issue 12 REFUSED

// Changed per review. REFUSED
// Added in review round 3. REFUSED
// Not on this branch's base. REFUSED
// See https://github.com/richard-whittemore/TrendInvesting/issues/432 REFUSED
// See https://github.com/richard-whittemore/TrendInvesting/pull/775 REFUSED
// (#81) REFUSED
// Fixed in PR#9 too. REFUSED
// REFUSED: a reference split across lines, alert issues
// 201 down to 1, is still one reference.
// REFUSED: and so is a PR
// 45 broken after its marker.
// See richard-whittemore/TrendInvesting#432. REFUSED
// Tracked as GH-432. REFUSED
