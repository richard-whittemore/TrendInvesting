package phonemask

import (
	"reflect"
	"testing"
)

// The service mask needs the offsets of each complete in-word account, to
// mask the original text where it read an upper-cased copy
// (docs/manual/operator.md, "Checking the switch").
func TestIndexInWords(t *testing.T) {
	for _, tc := range []struct {
		text string
		want [][]int
	}{
		{"", nil},
		{"DUPLICATE DURATION xDFABCy xDU12y xU000001y", nil},
		{"DU0000001end", [][]int{{0, 9}}},
		{"startDFX0000002", [][]int{{5, 15}}},
		{"aU000000003bDU0000004c", [][]int{{1, 11}, {12, 21}}},
		{"U0000001DU0000002", [][]int{{0, 8}, {8, 17}}},
		{"éDU0000001", [][]int{{2, 11}}},
		{"du0000001", nil},
	} {
		if got := IndexInWords(tc.text); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("in-word accounts in %q = %v, want %v", tc.text, got, tc.want)
		}
	}
}
