package report

import (
	"strings"
	"testing"
)

// TestEveryTitleTakesItsOwnWhatToDo: a title rendered from each format of
// the table, its values filled with words that could themselves read as
// another title's ("x withheld"), takes that format's own
// sentence, so a title two formats match takes the more specific one
// ("order X not acknowledged" is not "order X acknowledged").
func TestEveryTitleTakesItsOwnWhatToDo(t *testing.T) {
	formats := WhatToDoTitles()
	if len(formats) != len(whatToDo) || len(formats) < 30 {
		t.Fatalf("WhatToDoTitles gives %d formats of %d", len(formats), len(whatToDo))
	}
	for i, format := range formats {
		for _, fill := range []string{"joint", "x withheld", "98%"} {
			title := titleVerb.ReplaceAllStringFunc(format, func(v string) string {
				if v == "%%" {
					return "%"
				}
				return fill
			})
			if got := WhatToDo(title); got != whatToDo[i].do {
				t.Errorf("%q (from %q) takes %q, want %q", title, format, got, whatToDo[i].do)
			}
		}
	}
}

func TestAnUnknownTitlePointsToTheManualsIndexOfAlerts(t *testing.T) {
	got := WhatToDo("joint: a title no table knows")
	if got != whatToDoFallback || !strings.Contains(got, "Which chapter explains each alert") {
		t.Errorf("WhatToDo = %q", got)
	}
}
