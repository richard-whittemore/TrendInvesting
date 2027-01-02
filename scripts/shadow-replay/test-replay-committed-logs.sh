#!/bin/bash
# Tests for the shadow replay the release and the nightly run on main make
# of the committed synthetic logs (docs/manual/shadow-replay.md, "In the
# release and nightly on main"). It checks:
# - the script runs the named engine's shadow-replay on the committed logs'
#   folder, with the candidate tree as -repo, and passes -expected only when
#   the committed declarations file exists;
# - the script preserves a non-zero engine status, prints the report and
#   also writes it to the summary page in a GitHub Actions run;
# - both scripts require exit 0 and one complete PASS at the very end
#   (exact or declared differences, with or without older logs). A missing
#   or truncated verdict, a FAIL or a second PASS fails even on exit 0;
# - a missing or non-executable engine fails before anything runs, and the
#   diagnostic for a missing one names it, on the terminal and in a
#   release's recorded result;
# - the committed logs are checked against their SHA256SUMS before the
#   engine runs: a log cut or edited, a log the list does not name, a listed
#   log that is missing, a name listed twice, a malformed line or no list at
#   all fails, and the engine is never run;
# - write-release-result.sh records that replay for a release: the report,
#   then PASS only when the replay exited 0 and its report ends in the
#   engine's own PASS line, else FAIL, with the result's SHA-256. It judges
#   the engine's report alone, as the nightly run does, so a checksum line
#   for a log named FAIL... is no verdict. It checks the report even if the
#   replay script wrongly exits 0. A FAIL is
#   recorded and exits 0, and a result that cannot be written fails;
# - engine-program.sh names ti-engine from ti-release's real list, beside
#   other engine-class programs, and fails, naming nothing, on a list that
#   lacks ti-engine, gives it another class, lists it twice or cannot be
#   read; both workflows replay the program it names and look up no other
#   way;
# - the release workflow records the replay of the program it built, before
#   it attests or publishes, attests and publishes the result, and keeps it
#   out of checksums.txt; the nightly workflow replays main's own Linux
#   build; in both, the script's status is the step's and the job's: nothing
#   after it, no `|| true`, no continue-on-error and no if: on the step, on
#   any step after it or on the job, and the step has a timeout.
# The workflows and the stand-in hold literal $ expressions, matched as text.
# shellcheck disable=SC2016
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script=$here/replay-committed-logs.sh
logs=$root/cmd/engine/testdata/shadow-replay
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A run of this test inside a GitHub Actions job must not write that job's
# summary page; the summary cases below name a file of their own.
unset GITHUB_STEP_SUMMARY

failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

# The PASS forms in internal/shadow/report.go, WriteReport.
exact="PASS: every decision of 1 session(s) in 1 log(s) matched production's exactly"
declared="PASS: every decision of 30 session(s) in 1 log(s) matched production's, but for 1 declared difference(s) shown above"
older='; 2 log(s) recorded under older rules are reported above'
export STANDIN_REPORT="stand-in report\n$exact\n"

# A stand-in engine records its arguments, prints the chosen report and
# exits with STANDIN_EXIT.
cat >"$work/ti-engine" <<'STANDIN'
#!/bin/bash
printf '%s\n' "$@" >"$STANDIN_ARGS"
printf '%b' "${STANDIN_MESSAGES:-}" >&2
printf '%b' "$STANDIN_REPORT"
exit "${STANDIN_EXIT:-0}"
STANDIN
chmod +x "$work/ti-engine"
export STANDIN_ARGS=$work/args

# Passing: the arguments, in order, and the report printed.
s=0
STANDIN_EXIT=0 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" = 0 || fail "a passing replay exited $s: $(cat "$work/out")"
grep -q 'stand-in report' "$work/out" || fail "the engine's report is not printed"
if test -f "$logs/expected.json"; then
  want=$(printf '%s\n' shadow-replay -repo "$root" -expected "$logs/expected.json" "$logs")
else
  want=$(printf '%s\n' shadow-replay -repo "$root" "$logs")
fi
test "$(cat "$work/args")" = "$want" || fail "the engine was run with $(tr '\n' ' ' <"$work/args"), want $(echo "$want" | tr '\n' ' ')"

# -expected is passed exactly when the declarations file exists: checked on
# a copy of the tree's layout so the real folder is never written. The copy
# holds one log with its SHA-256 listed.
fake=$work/tree
flogs=$fake/cmd/engine/testdata/shadow-replay
mkdir -p "$fake/scripts/shadow-replay" "$flogs"
cp "$script" "$here/verdict.py" "$fake/scripts/shadow-replay/" || fail "the replay script or verdict check is missing"
echo 'a synthetic log' >"$flogs/a-1.0.0.log"
if command -v sha256sum >/dev/null 2>&1; then sum_of() { sha256sum "$1" | cut -d' ' -f1; }; else sum_of() { shasum -a 256 "$1" | cut -d' ' -f1; }; fi
good_sums="$(sum_of "$flogs/a-1.0.0.log")  a-1.0.0.log"
printf '%s\n' "$good_sums" >"$flogs/SHA256SUMS"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with no declarations"
grep -qx -- -expected "$work/args" && fail "-expected was passed with no declarations file"
echo '{}' >"$fake/cmd/engine/testdata/shadow-replay/expected.json"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >/dev/null 2>&1 || fail "the replay failed on a tree with declarations"
grep -qx -- "$fake/cmd/engine/testdata/shadow-replay/expected.json" "$work/args" || fail "the declarations file was not passed with -expected"

# The logs are checked against SHA256SUMS before the engine runs: each way
# a log can differ from the list fails, and the engine is never run, so a
# cut log never replays fewer sessions and passes (AGENTS.md rule 6).
rm -f "$flogs/expected.json"
sums_refused() {
  local what=$1
  rm -f "$work/args"
  s=0
  "$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
  test "$s" != 0 || fail "a tree with $what passed"
  test ! -f "$work/args" || fail "the engine ran on a tree with $what"
  grep -q 'SHA256SUMS' "$work/out" || fail "the failure on a tree with $what does not name SHA256SUMS: $(cat "$work/out")"
}
cp "$flogs/a-1.0.0.log" "$work/a.saved"
printf 'a synthetic' >"$flogs/a-1.0.0.log"
sums_refused 'a log cut short'
echo 'an edited log' >"$flogs/a-1.0.0.log"
sums_refused 'an edited log'
cp "$work/a.saved" "$flogs/a-1.0.0.log"
echo 'unlisted' >"$flogs/b-1.0.0.log"
sums_refused 'a log the list does not name'
rm -f "$flogs/b-1.0.0.log"
echo 'unlisted' >"$flogs/.hidden.log"
sums_refused 'an unlisted hidden log'
rm -f "$flogs/.hidden.log"
hidden=$'.hidden\na-1.0.0.log'
echo 'unlisted' >"$flogs/$hidden"
sums_refused 'an unlisted hidden log with a listed name after a newline'
rm -f "$flogs/$hidden"
echo 'unlisted' >"$flogs/-ea-1.0.0.log"
sums_refused 'an unlisted log starting with -e followed by a listed name'
rm -f "$flogs/-ea-1.0.0.log"
echo 'a synthetic log' >"$flogs/-dash.log"
printf '%s  -dash.log\n' "$(sum_of "$flogs/-dash.log")" >>"$flogs/SHA256SUMS"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || fail "a listed -dash.log failed: $(cat "$work/out")"
rm -f "$flogs/-dash.log"
printf '%s\n%s  b-1.0.0.log\n' "$good_sums" "$(sum_of "$work/a.saved")" >"$flogs/SHA256SUMS"
sums_refused 'a listed log that is missing'
printf '%s\n%s\n' "$good_sums" "$good_sums" >"$flogs/SHA256SUMS"
sums_refused 'a name listed twice'
printf '%s\nnot a sum line\n' "$good_sums" >"$flogs/SHA256SUMS"
sums_refused 'a malformed line in the list'
rm -f "$flogs/SHA256SUMS"
sums_refused 'no SHA256SUMS'
printf '%s\n' "$good_sums" >"$flogs/SHA256SUMS"
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || fail "the replay failed on a tree whose logs match SHA256SUMS: $(cat "$work/out")"

# Failing: the engine's FAIL is the script's failure.
s=0
STANDIN_EXIT=1 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a failing replay passed"
grep -q 'stand-in report' "$work/out" || fail "a failing replay's report is not printed"

# The engine's non-zero exit status is preserved, so a FAIL (1) and a log it
# cannot read (another status) both fail the step that runs it.
s=0
STANDIN_EXIT=3 "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" = 3 || fail "an engine that exited 3 made the script exit $s"

# In a GitHub Actions run the report also goes to the run's summary page,
# under its heading, pass or fail, and the result is still the engine's.
for code in 0 1; do
  rm -f "$work/summary"
  s=0
  GITHUB_STEP_SUMMARY=$work/summary STANDIN_EXIT=$code "$script" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
  test "$s" = "$code" || fail "with a summary page, an engine that exited $code made the script exit $s"
  grep -q 'stand-in report' "$work/out" || fail "with a summary page, the report (exit $code) is not printed"
  grep -qx '### Shadow replay of the committed synthetic logs' "$work/summary" 2>/dev/null || fail "the summary page (exit $code) has no shadow replay heading"
  grep -q 'stand-in report' "$work/summary" 2>/dev/null || fail "the report (exit $code) is not on the summary page"
done

# The summary page shows this check's own result, not only the report: a
# complete PASS with a failing exit status, or a malformed report on exit
# 0, is shown as a FAIL there.
summary_result() {
  local what=$1 want=$4
  rm -f "$work/summary"
  GITHUB_STEP_SUMMARY=$work/summary STANDIN_REPORT=$2 STANDIN_EXIT=$3 "$script" "$work/ti-engine" >/dev/null 2>&1 || true
  grep -qx "Result of this check: $want" "$work/summary" 2>/dev/null || fail "the summary page for $what does not show the result $want: $(cat "$work/summary" 2>/dev/null)"
}
summary_result 'a passing replay' "$exact\n" 0 PASS
summary_result 'a PASS with a failing exit status' "$exact\n" 1 FAIL
summary_result 'a malformed report on exit 0' 'PASS: every decision\n' 0 FAIL

# The engine's standard error is kept apart from its report: a diagnostic
# with no newline cannot join a FAIL line on standard output, a verdict line
# on standard error fails the replay, and an ordinary message does not.
messages() {
  local what=$1 want=$4
  local -x STANDIN_MESSAGES=$2 STANDIN_REPORT=$3 STANDIN_EXIT=0
  s=0
  "$script" "$work/ti-engine" >"$work/out" 2>"$work/err" || s=$?
  if test "$want" = PASS; then
    test "$s" = 0 || fail "$what exited $s: $(cat "$work/err")"
  else
    test "$s" != 0 || fail "$what passed"
  fi
}
messages 'an unterminated diagnostic before a FAIL' 'warning' "FAIL: 1 undeclared difference(s)\n$exact\n" FAIL
messages 'a FAIL on standard error' 'FAIL: 1 undeclared difference(s)\n' "$exact\n" FAIL
messages 'a second PASS on standard error' "$exact\n" "$exact\n" FAIL
messages 'standard error that is not UTF-8' '\377\n' "$exact\n" FAIL
messages 'an ordinary message on standard error' 'reading logs\n' "$exact\n" PASS
grep -q 'reading logs' "$work/out" && fail "the engine's standard error is printed on standard output"
grep -q 'reading logs' "$work/err" || fail "the engine's standard error is not printed"

# No engine, or one that cannot run, fails before anything runs.
rm -f "$work/args"
s=0
"$script" "$work/missing" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a missing engine passed"
test ! -f "$work/args" || fail "something ran with a missing engine"
grep -qF "$work/missing is not an executable engine program" "$work/out" || fail "a missing engine is not named in the diagnostic: $(cat "$work/out")"
s=0
"$script" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "no engine named passed"

# A release's result (docs/manual/shadow-replay.md, "In the release and
# nightly on main"): the last line is PASS only for a replay that exited 0
# and whose report ends in the engine's PASS line.
writer=$here/write-release-result.sh
# result WHAT REPORT STATUS WANT: only a PASS succeeds in the nightly run.
# The writer records WANT and exits 0 for either verdict.
result() {
  local what=$1 want=$4 last
  local -x STANDIN_REPORT=$2 STANDIN_EXIT=$3
  s=0
  "$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
  if test "$want" = PASS; then
    test "$s" = 0 || fail "nightly: $what exited $s"
  else
    test "$s" != 0 || fail "nightly: $what passed"
  fi
  rm -rf "$work/result"
  mkdir "$work/result"
  s=0
  "$writer" "$work/ti-engine" "$work/result" >"$work/out" 2>&1 || s=$?
  test "$s" = 0 || fail "recording $what exited $s: $(cat "$work/out")"
  last=$(tail -n 1 "$work/result/shadow-replay.txt" 2>/dev/null || true)
  test "$last" = "$want" || fail "$what is recorded as '$last', want $want"
  test "$(grep -cxE 'PASS|FAIL' "$work/result/shadow-replay.txt" 2>/dev/null)" = 1 || fail "$what has more or less than one verdict line"
  test "$(cat "$work/result/shadow-replay.sha256" 2>/dev/null)" = "$(sum_of "$work/result/shadow-replay.txt")  shadow-replay.txt" || fail "the checksum file for $what is not the result's"
  test "$(find "$work/result" -type f | wc -l | tr -d ' ')" = 2 || fail "recording $what left other files: $(ls -A "$work/result")"
}
result 'a passing replay' "compared\n$exact\n" 0 PASS
grep -qx 'compared' "$work/result/shadow-replay.txt" 2>/dev/null || fail "the result does not hold the report"
grep -q 'compared' "$work/out" || fail "the report is not printed when the result is recorded"
result 'a failing replay' 'FAIL: 1 undeclared difference(s)\n' 1 FAIL
grep -q '1 undeclared' "$work/result/shadow-replay.txt" 2>/dev/null || fail "a FAIL result does not hold the report"
result 'a PASS line with a failing exit status' "$exact\n" 1 FAIL
result 'an engine that could not run' 'cannot execute\n' 126 FAIL
result 'a report with no verdict' 'compared\n' 0 FAIL
result 'an empty report' '' 0 FAIL
result 'a bare PASS prefix' 'PASS: \n' 0 FAIL
result 'a truncated PASS' 'PASS: every decision\n' 0 FAIL
result 'a truncated older-rules note' "$exact; 2 log(s)\n" 0 FAIL
result 'a PASS with trailing data after a NUL' "$exact\000other\n" 0 FAIL
result 'a FAIL followed by a PASS' "FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'two PASS lines' "$exact\n$exact\n" 0 FAIL
result 'a malformed FAIL before a PASS' "FAIL : 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a malformed PASS before a PASS' "PASS truncated\n$exact\n" 0 FAIL
result 'an indented FAILED before a PASS' "  FAILED one\n$exact\n" 0 FAIL
nbsp=$(printf '\302\240') emsp=$(printf '\342\200\203')
result 'a FAIL indented with a no-break space before a PASS' "${nbsp}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL indented with an em space before a PASS' "${emsp}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a report that is not UTF-8' "\377\n$exact\n" 0 FAIL
# A character that is neither printable nor a space or tab fails the report:
# a FAIL after one can look like a line of its own, or look indented.
cr=$(printf '\r_') cr=${cr%_}
lsep=$(printf '\342\200\250') bom=$(printf '\357\273\277') zwsp=$(printf '\342\200\213')
esc=$(printf '\033')
result 'a FAIL after a carriage return before a PASS' "progress${cr}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL after a line separator before a PASS' "x${lsep}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL after a byte-order mark before a PASS' "${bom}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL after a zero-width space before a PASS' "${zwsp}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL after a colour escape before a PASS' "${esc}[31mFAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
result 'a FAIL after a NUL before a PASS' "\000FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
# A code point Python calls printable can still render blank or as nothing,
# so a line is a verdict whatever precedes PASS or FAIL short of an ASCII
# letter. Each pair is a code point and its UTF-8 bytes.
for blank in 'U+3164 \343\205\244' 'U+115F \341\205\237' 'U+1160 \341\205\240' \
  'U+FFA0 \357\276\240' 'U+2800 \342\240\200' 'U+034F \315\217' 'U+FE0F \357\270\217' \
  'U+E0100 \363\240\204\200' 'U+17B4 \341\236\264'; do
  read -r name bytes <<<"$blank"
  result "a FAIL after $name before a PASS" "${bytes}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
  messages "a FAIL after $name on standard error" "${bytes}FAIL: 1 undeclared difference(s)\n" "$exact\n" FAIL
done
result 'a FAIL after punctuation before a PASS' "- FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
# The same code point inside the word, or a look-alike letter, leaves no four
# ASCII letters to match, so anything but printable ASCII, a tab or U+2026 is refused.
for hidden in 'U+034F F\315\217AIL' 'U+FE0F F\357\270\217AIL' 'U+0410 F\320\220IL'; do
  read -r name word <<<"$hidden"
  result "a FAIL holding $name before a PASS" "${word}: 1 undeclared difference(s)\n$exact\n" 0 FAIL
  messages "a FAIL holding $name on standard error" "${word}: 1 undeclared difference(s)\n" "$exact\n" FAIL
done
result 'a report line with an em dash' "compared \342\200\224 logs\n$exact\n" 0 FAIL
result 'a report line with an accented letter' "compared r\303\251sum\303\251\n$exact\n" 0 FAIL
result 'a report line with a delete byte' "compared\177\n$exact\n" 0 FAIL
messages 'an em dash on standard error' 'reading \342\200\224 logs\n' "$exact\n" FAIL
# A report refused for text the reader may not see says so.
summary_result 'an unreadable report' "${bom}stand-in\n$exact\n" 0 FAIL
grep -qx '(engine exited 0 but the report lacks a single complete final PASS or holds unreadable text)' "$work/summary" || fail "the summary page does not say an unreadable report may be the cause: $(cat "$work/summary")"
result 'a report line with a tab' "compared\tlogs\n$exact\n" 0 PASS
# The engine marks a shortened value and a masked account with U+2026, which
# is visible and is no letter: it is read, and a verdict after it counts.
ellipsis=$(printf '\342\200\246')
result 'a report with a shortened value and a masked account' "reported difference: account <account ${ellipsis}67>: recorded \"xx${ellipsis}\n$exact$older\n" 0 PASS
result 'a FAIL after an ellipsis before a PASS' "${ellipsis}FAIL: 1 undeclared difference(s)\n$exact\n" 0 FAIL
big=9223372036854775807 over=9223372036854775808
result 'the largest session count' "PASS: every decision of $big session(s) in 1 log(s) matched production's exactly\n" 0 PASS
result 'a session count beyond the engine' "PASS: every decision of $over session(s) in 1 log(s) matched production's exactly\n" 0 FAIL
result 'a log count beyond the engine' "PASS: every decision of 1 session(s) in $over log(s) matched production's exactly\n" 0 FAIL
result 'a declared count beyond the engine' "PASS: every decision of 1 session(s) in 1 log(s) matched production's, but for $over declared difference(s) shown above\n" 0 FAIL
result 'an older-rules count beyond the engine' "$exact; $over log(s) recorded under older rules are reported above\n" 0 FAIL
result 'a twenty-digit session count' "PASS: every decision of 10000000000000000000 session(s) in 1 log(s) matched production's exactly\n" 0 FAIL
result 'a zero session count' "PASS: every decision of 0 session(s) in 1 log(s) matched production's exactly\n" 0 FAIL
result 'a session count with a leading zero' "PASS: every decision of 01 session(s) in 1 log(s) matched production's exactly\n" 0 FAIL
result 'a FAIL line with a passing exit status' "$exact\nFAIL: two\n" 0 FAIL
result 'a report that goes on after its PASS line' "$exact\nmore\n" 0 FAIL
result 'an exact match with older logs' "$exact$older\n" 0 PASS
result 'declared differences' "$declared\n" 0 PASS
result 'declared differences with older logs' "$declared$older\n" 0 PASS
result 'a PASS line with no newline' "$exact" 0 PASS
# An engine named by a relative path is found from the caller's folder.
(cd "$work" && "$writer" ./ti-engine result) >"$work/out" 2>&1 || fail "recording an engine named by a relative path failed"
test "$(tail -n 1 "$work/result/shadow-replay.txt" 2>/dev/null)" = PASS || fail "an engine named by a relative path was not run"
# A replay refused before the engine runs is a FAIL too.
cp "$writer" "$fake/scripts/shadow-replay/" 2>/dev/null || fail "write-release-result.sh is missing"
echo 'an edited log' >"$flogs/a-1.0.0.log"
rm -rf "$work/result" && mkdir "$work/result"
"$fake/scripts/shadow-replay/write-release-result.sh" "$work/ti-engine" "$work/result" >"$work/out" 2>&1 || fail "recording a refused replay failed: $(cat "$work/out")"
test "$(tail -n 1 "$work/result/shadow-replay.txt" 2>/dev/null)" = FAIL || fail "a replay refused before the engine ran is not a FAIL"
cp "$work/a.saved" "$flogs/a-1.0.0.log"
# The writer judges the engine's own report, the text the nightly run
# judges, not the checksum lines printed before it: a log whose name begins
# with FAIL passes in both.
mv "$flogs/a-1.0.0.log" "$flogs/FAILOVER-1.0.0.log"
printf '%s  FAILOVER-1.0.0.log\n' "$(sum_of "$flogs/FAILOVER-1.0.0.log")" >"$flogs/SHA256SUMS"
s=0
"$fake/scripts/shadow-replay/replay-committed-logs.sh" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" = 0 || fail "nightly: a log named FAILOVER-1.0.0.log exited $s: $(cat "$work/out")"
rm -rf "$work/result" && mkdir "$work/result"
"$fake/scripts/shadow-replay/write-release-result.sh" "$work/ti-engine" "$work/result" >"$work/out" 2>&1 || fail "recording a log named FAILOVER-1.0.0.log failed: $(cat "$work/out")"
test "$(tail -n 1 "$work/result/shadow-replay.txt" 2>/dev/null)" = PASS || fail "a log named FAILOVER-1.0.0.log is recorded as a FAIL"
grep -q 'FAILOVER-1.0.0.log: OK' "$work/result/shadow-replay.txt" 2>/dev/null || fail "the result does not hold the checksum check"
grep -qx '== replay checks and messages ==' "$work/result/shadow-replay.txt" 2>/dev/null || fail "the result does not head the checks"
grep -qx '== engine report ==' "$work/result/shadow-replay.txt" 2>/dev/null || fail "the result does not head the engine report"
mv "$flogs/FAILOVER-1.0.0.log" "$flogs/a-1.0.0.log"
printf '%s\n' "$good_sums" >"$flogs/SHA256SUMS"
# A replay script that exits 0 with an incomplete report must still leave
# the writer with a FAIL (docs/manual/shadow-replay.md, "In the release
# and nightly on main").
cp "$work/ti-engine" "$fake/scripts/shadow-replay/replay-committed-logs.sh"
rm -rf "$work/result" && mkdir "$work/result"
STANDIN_REPORT='PASS: every decision\n' STANDIN_EXIT=0 \
  "$fake/scripts/shadow-replay/write-release-result.sh" "$work/ti-engine" "$work/result" >"$work/out" 2>&1 || fail "recording an incomplete report failed"
test "$(tail -n 1 "$work/result/shadow-replay.txt")" = FAIL || fail "the writer trusted a truncated PASS from a successful replay script"
for bad in "FAIL: 1 undeclared difference(s)\n$exact\n" "$exact\n$exact\n"; do
  rm -rf "$work/result" && mkdir "$work/result"
  STANDIN_REPORT=$bad STANDIN_EXIT=0 \
    "$fake/scripts/shadow-replay/write-release-result.sh" "$work/ti-engine" "$work/result" >"$work/out" 2>&1 || fail "recording a contradictory or repeated verdict failed"
  test "$(tail -n 1 "$work/result/shadow-replay.txt")" = FAIL || fail "the writer trusted a contradictory or repeated verdict from a successful replay script: $bad"
  (cd "$work/result" && { sha256sum -c shadow-replay.sha256 2>/dev/null || shasum -a 256 -c shadow-replay.sha256; }) >/dev/null || fail "the FAIL for a contradictory or repeated verdict has no matching checksum"
done
rm -rf "$work/result" && mkdir "$work/result"
s=0
"$writer" "$work/missing" "$work/result" >"$work/out" 2>&1 || s=$?
test "$s" = 0 || fail "recording a missing engine exited $s"
test "$(tail -n 1 "$work/result/shadow-replay.txt" 2>/dev/null)" = FAIL || fail "a missing engine is not a FAIL"
grep -qF "$work/missing is not an executable engine program" "$work/result/shadow-replay.txt" || fail "a missing engine's FAIL does not record the diagnostic naming it"
(cd "$work/result" && { sha256sum -c shadow-replay.sha256 2>/dev/null || shasum -a 256 -c shadow-replay.sha256; }) >/dev/null || fail "a missing engine's FAIL has no matching checksum"
# No result can be written, or none is asked for: the step fails.
s=0
"$writer" "$work/ti-engine" "$work/no-such-folder" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "a result that cannot be written passed"
s=0
"$writer" "$work/ti-engine" >"$work/out" 2>&1 || s=$?
test "$s" != 0 || fail "no folder named passed"

# The engine the workflows replay is ti-engine, read from ti-release's list
# (docs/manual/server.md, "What a release carries"): the real list first,
# then stand-in lists in the copied tree.
namer=$here/engine-program.sh
s=0
"$namer" >"$work/out" 2>"$work/err" || s=$?
test "$s" = 0 || fail "naming the engine of ti-release's own list exited $s: $(cat "$work/err")"
test "$(cat "$work/out")" = ti-engine || fail "the engine of ti-release's own list is named '$(cat "$work/out")', want ti-engine"
cp "$namer" "$fake/scripts/shadow-replay/" 2>/dev/null || fail "engine-program.sh is missing"
mkdir -p "$fake/deploy"
# names WHAT LIST STATUS WANT: with a release.sh that prints LIST and exits
# STATUS, the script names WANT, or fails and names nothing if WANT is empty.
names() {
  local what=$1 want=$4
  printf '%s\n' '#!/bin/bash' 'test "$*" = --programs || exit 9' "printf '$2'" "exit $3" >"$fake/deploy/release.sh"
  chmod +x "$fake/deploy/release.sh"
  s=0
  "$fake/scripts/shadow-replay/engine-program.sh" >"$work/out" 2>"$work/err" || s=$?
  test "$(cat "$work/out")" = "$want" || fail "$what names '$(cat "$work/out")', want '$want'"
  if test -n "$want"; then
    test "$s" = 0 || fail "$what exited $s: $(cat "$work/err")"
  else
    test "$s" != 0 || fail "$what passed"
    grep -q '^engine-program: ' "$work/err" || fail "$what does not say why it failed: $(cat "$work/err")"
  fi
}
names 'a list with one engine-class program' 'ti-engine engine\nti-reporter auto\n' 0 ti-engine
names 'a list with another engine-class program first' 'operator engine\nti-engine engine\n' 0 ti-engine
names 'a list without ti-engine' 'operator engine\nti-reporter auto\n' 0 ''
names 'a list with ti-engine in another class' 'ti-engine auto\noperator engine\n' 0 ''
names 'a list with ti-engine in no class' 'ti-engine\noperator engine\n' 0 ''
names 'a list with ti-engine twice' 'ti-engine engine\nti-engine engine\n' 0 ''
names 'a list with ti-engine in two classes' 'ti-engine engine\nti-engine auto\n' 0 ''
names 'an empty list' '' 0 ''
names 'a list that fails after ti-engine' 'ti-engine engine\n' 1 ''
rm -f "$fake/deploy/release.sh"
s=0
"$fake/scripts/shadow-replay/engine-program.sh" >"$work/out" 2>"$work/err" || s=$?
test "$s" != 0 && test ! -s "$work/out" || fail "a missing release.sh named an engine"

# The release workflow records the replay of the program it built, before
# the attestation and the release, and attests and publishes the result.
wf=$root/.github/workflows/release.yml
release_cmd='scripts/shadow-replay/write-release-result.sh "$RUNNER_TEMP/release/$engine" "$RUNNER_TEMP/release"'
replay=$(grep -nF "$release_cmd" "$wf" | head -1 | cut -d: -f1 || true)
build=$(grep -n 'deploy/build-engine.sh --out "$RUNNER_TEMP/release"' "$wf" | head -1 | cut -d: -f1 || true)
attest=$(grep -n 'actions/attest-build-provenance@' "$wf" | head -1 | cut -d: -f1 || true)
if test -z "$replay"; then
  fail "the release workflow does not shadow-replay the engine it built"
elif test -z "$build" || test -z "$attest" || test "$replay" -le "$build" || test "$replay" -ge "$attest"; then
  fail "the release workflow's shadow replay is not between the build and the attestation"
fi
# The attested list is checksums.txt and the result's two files, written
# after the replay; checksums.txt itself, which ti-release checks strictly,
# is written before the result exists, so it cannot list it.
grep -qxF '          subject-checksums: ${{ runner.temp }}/attest-subjects.txt' "$wf" || fail "the attestation does not cover attest-subjects.txt"
subjects=$(grep -nxF '          { cat checksums.txt && sha256sum shadow-replay.txt shadow-replay.sha256; } >"$RUNNER_TEMP/attest-subjects.txt"' "$wf" | cut -d: -f1 || true)
if test -z "$subjects"; then
  fail "the attested list is not checksums.txt and the shadow-replay result"
elif test -z "$replay" || test -z "$attest" || test "$subjects" -le "$replay" || test "$subjects" -ge "$attest"; then
  fail "the attested list is not written between the replay and the attestation"
fi
sums=$(grep -nF '>checksums.txt' "$wf" | cut -d: -f1)
test "$(printf '%s\n' "$sums" | grep -c .)" = 1 && test "$sums" -lt "${replay:-0}" || fail "checksums.txt is not written once, before the replay's result"
grep -qF '"${programs[@]}" checksums.txt attestation.sigstore.json shadow-replay.txt shadow-replay.sha256' "$wf" || fail "the release does not publish the shadow-replay result"

# replay_step_decides WORKFLOW COMMAND: the step that runs COMMAND ends with
# it, so its exit status is the step's (the run block's shell is bash -e),
# with nothing after it on its line (no `|| true`, no `|| status=$?`), and
# neither the step, any step after it nor any job carries
# continue-on-error or an if:, so a nightly FAIL, or a release result that
# could not be recorded, always fails the job and nothing after it runs; the step has its own timeout-minutes. The release workflow's
# alert job is left out: it must run after a failure, and
# scripts/release-tag/test_alert_failed_release.py pins it whole, so it
# cannot publish.
replay_step_decides() {
  local wf=$1 cmd=$2 step
  awk '/^  [A-Za-z0-9_-]+:/ { alert = ($1 == "alert:") } !alert { print }' "$wf" >"$work/deciding.yml"
  wf=$work/deciding.yml
  step=$(awk -v cmd="$cmd" '
    /^      - name:/ { if (found) exit; block = "" }
    { block = block $0 "\n" }
    index($0, cmd) { found = 1 }
    END { if (found) printf "%s", block }' "$wf")
  test -n "$step" || { fail "$wf has no step that runs $cmd"; return; }
  if printf '%s\n' "$step" | grep -Eq '^\s+(continue-on-error|if):'; then fail "$wf: the replay step has continue-on-error or an if:"; fi
  # A step after the replay with an if: (always(), !cancelled(), failure())
  # or continue-on-error could still run, or let the job go on, after a
  # FAIL, so an attestation or a release would follow a failed replay.
  local after
  after=$(awk -v cmd="$cmd" '
    index($0, cmd) { found = 1; next }
    found && /^      - name:/ { past = 1 }
    past { print }' "$wf")
  if printf '%s\n' "$after" | grep -Eq '^\s+(continue-on-error|if):'; then fail "$wf: a step after the replay has continue-on-error or an if:"; fi
  # The replay runs a build not yet trusted: a hang must end the step, not
  # hold the run for GitHub's six-hour default.
  printf '%s\n' "$step" | grep -Eq '^        timeout-minutes: [0-9]+$' || fail "$wf: the replay step has no timeout-minutes"
  if grep -Eq '^    (continue-on-error|if):' "$wf"; then fail "$wf: a job has continue-on-error or an if:"; fi
  local last
  last=$(printf '%s\n' "$step" | grep -v '^\s*$' | tail -1 | sed 's/^ *//')
  test "$last" = "$cmd" || fail "$wf: the replay step does not end with the replay itself (its last line is: $last)"
}
replay_step_decides "$wf" "$release_cmd"

# The check itself catches each way the step could stop deciding the job.
mutant() {
  local what=$1 expr=$2
  perl -pe "$expr" "$wf" >"$work/mutant.yml"
  cmp -s "$wf" "$work/mutant.yml" && { fail "the mutant ($what) changed nothing"; return; }
  # The check's own failures on a mutant are the expected result, not this
  # test's: they are counted, then taken back.
  local before=$failures
  replay_step_decides "$work/mutant.yml" "$release_cmd" 2>/dev/null
  if test "$failures" = "$before"; then
    fail "a release replay step with $what is not caught"
  else
    failures=$before
  fi
}
mutant '`|| true` after the replay' 's{(write-release-result\.sh "\$RUNNER_TEMP/release/\$engine" "\$RUNNER_TEMP/release")$}{$1 || true}'
mutant 'a command after the replay' 's{^(\s+)(scripts/shadow-replay/write-release-result\.sh .*)$}{$1$2\n$1true}'
# Escapes in the step's text are read as written: a literal \n that would
# split an echo line in two must not make the echo's argument look like the
# step's last command.
mutant 'the replay only echoed, behind a literal backslash-n' 's{^(\s+)(scripts/shadow-replay/write-release-result\.sh .*)$}{$1echo \\n$1$2}'
mutant 'continue-on-error on the step' 's{^(      - name: Shadow-replay.*)$}{$1\n        continue-on-error: true}'
mutant 'an if: on the step' 's{^(      - name: Shadow-replay.*)$}{$1\n        if: false}'
mutant 'continue-on-error on the job' 's{^(    runs-on:.*)$}{$1\n    continue-on-error: true}'
mutant 'an if: on the release job' 's{^(  release:)$}{$1\n    if: always()}'
mutant 'a second job that runs after a failed replay' 's{^(  alert:)$}{  publish:\n    if: always()\n$1}'
mutant 'if: always() on the attest step' 's{^(      - name: Attest the build)$}{$1\n        if: always()}'
mutant 'continue-on-error on the publish step' 's{^(      - name: Publish the release)$}{$1\n        continue-on-error: true}'
mutant 'no timeout on the replay step' 's{^\s+timeout-minutes:.*\n}{}'

# replays_named_engine WORKFLOW COMMAND: the step that runs COMMAND does
# nothing but name the engine with engine-program.sh, under set -e so a
# refusal fails the step, and run COMMAND; a lookup of the workflow's own
# would be one more line or a different one.
replays_named_engine() {
  local wf=$1 cmd=$2 got want
  got=$(awk -v cmd="$cmd" '
    /^      - name:/ { if (found) exit; block = ""; body = 0 }
    body && !/^ *#/ && NF { sub(/^ +/, ""); block = block $0 "\n" }
    /^        run: \|$/ { body = 1 }
    index($0, cmd) { found = 1 }
    END { if (found) printf "%s", block }' "$wf")
  want=$(printf '%s\n' 'set -euo pipefail' 'engine=$(scripts/shadow-replay/engine-program.sh)' "$cmd")
  test "$got" = "$want" || fail "$wf: the replay step does not replay just the engine engine-program.sh names; it runs: $got"
}
nightly_cmd='scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/build/$engine"'
replays_named_engine "$wf" "$release_cmd"
replays_named_engine "$root/.github/workflows/shadow-replay-nightly.yml" "$nightly_cmd"
# The check catches a workflow with a lookup of its own, a name written in
# it, or a refusal it ignores.
lookup_mutant() {
  local what=$1 expr=$2 file cmd before
  for file in release.yml shadow-replay-nightly.yml; do
    cmd=$release_cmd
    test "$file" = release.yml || cmd=$nightly_cmd
    perl -pe "$expr" "$root/.github/workflows/$file" >"$work/mutant.yml"
    cmp -s "$root/.github/workflows/$file" "$work/mutant.yml" && { fail "the $file mutant ($what) changed nothing"; continue; }
    before=$failures
    replays_named_engine "$work/mutant.yml" "$cmd" 2>/dev/null
    if test "$failures" = "$before"; then fail "$file with $what is not caught"; else failures=$before; fi
  done
}
lookup_mutant 'its own lookup' 's{engine=\$\(scripts/shadow-replay/engine-program\.sh\)}{engine=\$(deploy/release.sh --programs | awk "{ print }")}'
lookup_mutant 'a second lookup after the script' 's{^(\s+)(engine=\$\(scripts/shadow-replay/engine-program\.sh\))$}{$1$2\n$1engine=operator}'
lookup_mutant 'a name written in it' 's{engine=\$\(scripts/shadow-replay/engine-program\.sh\)}{engine=ti-engine}'
lookup_mutant 'a refusal ignored' 's{(engine-program\.sh\))$}{$1 || true}'

# The nightly run on main: scheduled, on main only, builds main's Linux
# program the release's way and replays it; read-only.
nw=$root/.github/workflows/shadow-replay-nightly.yml
if test ! -f "$nw"; then
  fail "there is no nightly shadow replay workflow"
else
  grep -Eq '^\s+schedule:' "$nw" || fail "the nightly shadow replay is not scheduled"
  grep -Eq -- '- cron: ' "$nw" || fail "the nightly shadow replay has no cron"
  grep -q 'ref: main' "$nw" || fail "the nightly shadow replay does not check out main"
  grep -q 'deploy/build-engine.sh --out "$RUNNER_TEMP/build"' "$nw" || fail "the nightly shadow replay does not build the release's program"
  grep -q 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/build/$engine"' "$nw" || fail "the nightly shadow replay does not replay the program it built"
  if grep -Eq 'contents: write|id-token: write|secrets\.' "$nw"; then fail "the nightly shadow replay writes or reads a secret"; fi
  if grep -E '^\s*(- )?uses:' "$nw" | grep -Ev '@[0-9a-f]{40} #'; then fail "an action in the nightly shadow replay is not pinned by SHA"; fi
  grep -q 'timeout-minutes:' "$nw" || fail "the nightly shadow replay has no timeout"
  replay_step_decides "$nw" 'scripts/shadow-replay/replay-committed-logs.sh "$RUNNER_TEMP/build/$engine"'
fi
if command -v actionlint >/dev/null 2>&1; then
  (cd "$root" && actionlint .github/workflows/release.yml) || fail "actionlint rejects the release workflow"
  if test -f "$nw"; then (cd "$root" && actionlint .github/workflows/shadow-replay-nightly.yml) || fail "actionlint rejects the nightly workflow"; fi
fi

test "$failures" = 0 || { echo "test-replay-committed-logs: $failures failure(s)" >&2; exit 1; }
echo "test-replay-committed-logs: ok"
