package main

import "testing"

// A mark that could not be constructed or stamped after a dry release
// leaves the typed failure and the release as evidence only (ADR 0030 §3).
func TestUnrecordableFatalMark(t *testing.T) {
	for _, fault := range []string{"build", "stamp"} {
		for _, kind := range []string{"F", "S"} {
			tc := conclusionCase{kind + "/bad_mark/" + fault, kind, 3, missingMark}
			t.Run(tc.name, tc.exercise)
		}
	}
}
