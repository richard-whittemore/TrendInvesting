package restart

import "testing"

// DeclareRecoverableBoostRules makes the readers treat rules as listed in
// targetweight.BoostRecoverableRules for the rest of the test, restoring
// the production list afterwards. It swaps a package variable, so a test
// that calls it must not call t.Parallel (ADR 0016, note of 2026-12-25).
func DeclareRecoverableBoostRules(t testing.TB, rules ...string) {
	t.Helper()
	saved := recoverableBoostRules
	recoverableBoostRules = func() []string { return rules }
	t.Cleanup(func() { recoverableBoostRules = saved })
}

// RecoverableBoostRules is the list the readers consult.
func RecoverableBoostRules() []string { return recoverableBoostRules() }
