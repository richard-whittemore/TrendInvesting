package main

import (
	"strings"
	"testing"
)

// The manual rehearsal runs only what the manual's reader is shown under the
// named heading (docs/manual/operator.md, "The kill switch").

func TestManualSectionStopsAtAnAdjacentHeading(t *testing.T) {
	for _, next := range []string{"## Other", "# Other"} {
		section, found := sectionsIn("## Wanted\n"+next+"\n```sh\nrun\n```\n", "## Wanted")
		if found != 1 || section != "" {
			t.Errorf("before %q: found %d, section %q, want one empty section", next, found, section)
		}
	}
}

// An indented fence opens a code block too, so a # line inside it is never a
// heading and a heading after it still ends the section.
func TestManualSectionReadsIndentedFences(t *testing.T) {
	block := "  ```sh\n# a shell comment\nrun\n  ```\n"
	section, found := sectionsIn("## Wanted\n"+block+"## Other\n```sh\nother\n```\n", "## Wanted")
	if found != 1 || section != block {
		t.Errorf("found %d, section %q, want one section %q", found, section, block)
	}
}

func TestManualFlagCountsEverySpelling(t *testing.T) {
	for _, flag := range []string{"-account", "-out"} {
		for _, call := range [][]string{
			{"-" + flag, "a", flag, "b"},
			{flag + "=a", flag, "b"},
			{"-" + flag + "=a", flag, "b"},
			{flag, "b", "-" + flag, "a"},
			{flag, "b", flag + "=a"},
			{flag + "=a"},
			{"-" + flag, "a"},
		} {
			if value, ok := soleFlagValue(call, flag); ok {
				t.Errorf("%q: %s accepted with value %q", call, flag, value)
			}
		}
		call := []string{flag + "-file=x", flag, ""}
		if value, ok := soleFlagValue(call, flag); !ok || value != "" {
			t.Errorf("%q: %s = %q, %t, want an empty value", call, flag, value, ok)
		}
	}
}

func TestManualHidesCommentedInstructions(t *testing.T) {
	const block = "```sh\nrun\n```\n"
	const sentence = "To release, use `{}` now."
	const prose = "To release, use `x` now.\n"
	for _, c := range []struct {
		name, body      string
		commands, lines int
	}{
		{"shown", prose + block, 1, 1},
		{"commented", "<!--\n" + prose + block + "-->\n", 0, 0},
		{"commented on one line", "<!-- " + prose[:len(prose)-1] + " -->\n", 0, 0},
		{"unclosed comment", "<!--\n" + prose + block, 0, 0},
		{"commented fence before a shown block", "<!--\n```\n-->\n" + prose + block, 1, 1},
		{"around a comment", "<!-- a --> " + prose + "<!-- b -->\n" + block + "<!--\n" + block + prose + "-->\n", 1, 1},
		{"comment marker in a code span", "Type `<!--` first.\n" + prose + block, 1, 1},
		{"comment marker in a block", "```sh\necho '<!--'\n```\n" + prose + block, 1, 1},
		{"prose only in a block", "```text\n" + prose + "```\n" + block, 1, 0},
		{"prose only in an indented block", "- item\n\n  ```text\n  " + prose + "  ```\n" + block, 1, 0},
		{"prose split by a block", "To release,\n" + block + "use `x` now.\n", 1, 0},
	} {
		section, found := sectionsIn("## Wanted\n"+c.body, "## Wanted")
		commands, lines := len(commandsIn(section, "run")), len(proseMatches(section, sentence))
		if found != 1 || commands != c.commands || lines != c.lines {
			t.Errorf("%s: found %d, commands %d, instructions %d, want 1, %d, %d", c.name, found, commands, lines, c.commands, c.lines)
		}
	}
	for _, markdown := range []string{"<!--\n## Wanted\n-->\n", "<!-- a\n## Wanted\n"} {
		if _, found := sectionsIn(markdown, "## Wanted"); found != 0 {
			t.Errorf("%q: found %d commented headings, want 0", markdown, found)
		}
	}
	if section, _ := sectionsIn("## Wanted\n<!--\n## Other\n-->\n"+block, "## Wanted"); !strings.Contains(section, block) {
		t.Errorf("a commented heading ended the section: %q", section)
	}
}
