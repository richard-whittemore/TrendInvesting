package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A run naming a momentum, a Boost and a glide export prints the three
// input lines in that order and then the merged report; the golden file
// pins every byte, so any change to the order of the comparisons or to the
// wording of the report shows here.
func TestAMixedRunPrintsItsInputsAndReportsInAFixedOrder(t *testing.T) {
	rows := boostRows(t, 300, 210)
	boostPath := writeOrders(t, []order{{ID: 2, Tag: boostTag(t, rows)}})
	momentumPath := writeOrders(t, []order{{ID: 1, Tag: monthTag}})
	glidePath := writeOrders(t, []order{{ID: 1, Tag: glideTag}})
	var out, errs bytes.Buffer
	pass, err := run([]string{
		"-glide", "G=" + glidePath, "-glide-months", "G=2002-08..2002-09",
		"-boost", "BX=" + boostPath, "-sessions", "BX=" + plan(t, rows),
		"-momentum", "FU=" + momentumPath, "-months", "FU=2009-06,2009-07",
	}, &out, &errs)
	if err != nil {
		t.Fatal(err)
	}
	if pass {
		t.Error("the run has failing checks, so it must not pass")
	}
	golden := filepath.Join("testdata", "mixed_run.golden")
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != string(want) {
		t.Errorf("report differs from %s:\n%s", golden, out.String())
	}
}

// The first problem named is the one reported: a months list for no export
// is found before a run without months, in the order momentum, Boost, then
// the remaining kinds; and the two wordings of a missing plan differ.
func TestTheFirstProblemOfSeveralIsTheOneReported(t *testing.T) {
	good := writeOrders(t, []order{{ID: 1, Tag: monthTag}})
	plan2 := writePlan(t, "2001-01-01", "2001-01-02", 2)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"momentum months before boost sessions": {[]string{"-momentum", "A=" + good, "-months", "B=2009-06", "-sessions", "C=" + plan2}, "B has months but no export"},
		"boost sessions before glide months":    {[]string{"-boost", "A=" + good, "-sessions", "A=" + plan2, "-sessions", "C=" + plan2, "-glide-months", "D=2002-08"}, "C has sessions but no export"},
		"glide months for no run":               {[]string{"-glide", "A=" + good, "-glide-months", "A=2002-08", "-glide-months", "D=2002-08"}, "D has months but no export"},
		"momentum run without months":           {[]string{"-momentum", "A=" + good, "-glide", "B=" + good}, "A has no planned months"},
		"momentum before boost":                 {[]string{"-boost", "B=" + good, "-momentum", "A=" + good}, "A has no planned months"},
		"boost run without sessions":            {[]string{"-boost", "B=" + good, "-glide", "G=" + good}, "B has no planned sessions"},
		"glide run without months":              {[]string{"-glide", "G=" + good}, "G: has no planned months"},
		"a bad momentum month list":             {[]string{"-momentum", "A=" + good, "-months", "A=2009-6"}, `A: months: "2009-6" is not a YYYY-MM month`},
	} {
		t.Run(name, func(t *testing.T) {
			var out, errs bytes.Buffer
			_, err := run(c.args, &out, &errs)
			if err == nil || err.Error() != c.want {
				t.Errorf("error %v, want %q", err, c.want)
			}
		})
	}
}
