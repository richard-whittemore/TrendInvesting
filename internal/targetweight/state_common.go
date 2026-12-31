package targetweight

import "errors"

// errEarlierGroupUndecided marks a fact whose earlier committed group
// the opening cannot identify (ADR 0030 §§2, 4).
var errEarlierGroupUndecided = errors.New("earlier group undecided")
