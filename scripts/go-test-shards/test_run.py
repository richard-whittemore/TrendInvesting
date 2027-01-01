"""Tests of run.py: the sharded Go package's tests are split so every test go
test -list reports runs in exactly one shard, and the shards' coverage
profiles merge into one whose counters are summed (docs/development.md,
"Sharded Go tests")."""
from decimal import Decimal
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest
from unittest import mock

RUN = Path(__file__).resolve().parent / "run.py"
spec = importlib.util.spec_from_file_location("go_test_shards_run", RUN)
run = importlib.util.module_from_spec(spec)
spec.loader.exec_module(run)


class RecordTimesTest(unittest.TestCase):
    def record(self, *args, events=""):
        return subprocess.run([sys.executable, str(RUN.with_name("record_times.py")), *args],
                              input=events, text=True, capture_output=True, timeout=10)

    def manifests(self, *contents):
        with tempfile.TemporaryDirectory() as folder:
            paths = []
            for i, data in enumerate(contents):
                path = Path(folder) / f"engine-{i + 1}.json"
                path.write_text(data)
                paths.append(path)
            return self.record("--manifests", *paths)

    def test_manifests_take_each_tests_largest_observation_across_runs(self):
        result = self.manifests('{"times":{"TestB":3.12,"TestA":0.5}}', '{"times":{}}',
                                '{"times":{"TestA":1.25,"TestB":2,"FuzzC":0}}')
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, '{\n  "FuzzC": 0.00,\n  "TestA": 1.25,\n  "TestB": 3.12\n}\n')

    def test_refit_requires_input_and_at_least_one_measurement(self):
        for contents in ((), ('{"times":{}}',)):
            with self.subTest(contents=contents):
                result = self.manifests(*contents)
                self.assertNotEqual(result.returncode, 0)
                self.assertEqual(result.stdout, "")

    def test_invalid_manifest_refuses_the_whole_refit(self):
        for data in ('', '[]', '{}', '{"times":[]}', '{"times":null}', '{"times":{},"times":{}}',
                     '{"times":{"TestA":1,"TestA":2}}', '{"times":{"":1}}', '{"times":{"TestA/sub":1}}',
                     *('{"times":{"TestA":' + value + '}}' for value in
                       ('true', '"1"', 'null', '-1', 'NaN', 'Infinity', '1e999'))):
            with self.subTest(data=data):
                result = self.manifests('{"times":{"TestB":4}}', data)
                self.assertEqual(result.returncode, 1)
                self.assertIn("engine-2.json", result.stderr)
                self.assertNotIn("Traceback", result.stderr)
                self.assertEqual(result.stdout, "")

    def test_no_completed_top_level_tests_is_an_error(self):
        result = self.record(events='{"Action":"pass","Test":"TestB/sub","Elapsed":1}\n')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("no top-level tests", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_reads_a_path(self):
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "events.json"
            path.write_text('{"Action":"pass","Test":"TestFirstState","Elapsed":8.72}\n')
            result = self.record(str(path))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads(result.stdout), {"TestFirstState": 8.72})

    def test_records_only_completed_top_level_tests_from_stdin(self):
        result = self.record(events="""noise before JSON
{"Action":"run","Test":"TestOther"}
{"Action":"pass","Test":"TestB/sub","Elapsed":1.1}
{"Action":"pass","Test":"TestB","Elapsed":1.38}
{"Action":"fail","Test":"TestA","Elapsed":2.456}
{"Action":"skip","Test":"TestC","Elapsed":0}
{"Action":"pass","Elapsed":4.2}
""")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, '{\n  "TestA": 2.46,\n  "TestB": 1.38,\n  "TestC": 0.00\n}\n')


    def test_events_from_two_packages_are_refused(self):
        # A ./... log would let another package's same-named test overwrite this one's time.
        result = self.record(events='{"Action":"pass","Package":"p/a","Test":"TestA","Elapsed":1}\n'
                                    '{"Action":"pass","Package":"p/b","Test":"TestA","Elapsed":9}\n')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("more than one package", result.stderr)
        self.assertEqual(result.stdout, "")

    def test_a_test_finishing_twice_is_refused(self):
        # A -count=2 log would keep only the last run's time.
        result = self.record(events='{"Action":"pass","Package":"p/a","Test":"TestA","Elapsed":1}\n'
                                    '{"Action":"pass","Package":"p/a","Test":"TestA","Elapsed":9}\n')
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("TestA finished more than once", result.stderr)
        self.assertEqual(result.stdout, "")


class EngineTimesTest(unittest.TestCase):
    def test_engine_tests_do_not_depend_on_verbose_mode(self):
        tests = list((RUN.parents[2] / "cmd/engine").glob("*_test.go"))
        self.assertTrue(tests)
        for path in tests:
            with self.subTest(path=path.name):
                self.assertNotRegex(path.read_text(), r"\btesting\s*\.\s*Verbose\b")

    @unittest.skipUnless(shutil.which("go"), "go is not on PATH")
    def test_failed_shard_keeps_diagnostics_from_real_go_test_json(self):
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "go.mod").write_text("module example.com/shard\n")
            (root / "shard_test.go").write_text("""package shard

import (
    "fmt"
    "testing"
)

func TestFailure(t *testing.T) { t.Error("assertion failed") }
func TestPass(t *testing.T) { fmt.Println("direct stdout") }
func TestPanic(t *testing.T) { panic("unexpected exit") }
""")
            result = subprocess.run(["go", "test", "-json"], cwd=root, text=True, capture_output=True,
                                    env=dict(os.environ, GOWORK="off"), timeout=120)
        self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
        display, _ = run.shard_output(result.stdout, {}, failed=True)
        for diagnostic in ("assertion failed", "direct stdout", "panic: unexpected exit"):
            self.assertIn(diagnostic, display, result.stderr)

    def test_ci_recipes_keep_the_literal_test_flags_used_by_isolated_tmp(self):
        makefile = (RUN.parents[2] / "Makefile").read_text()

        def flags(target):
            recipe = makefile.split(f"\n{target}:\n\t", 1)[1].splitlines()[0]
            return recipe.split(" -- ", 1)[1].split()

        local = flags("test")
        self.assertEqual(local, FLAGS)
        for target in ("rest-test", "engine-shard-test"):
            self.assertEqual(flags(target), local)

    def test_make_and_ci_pass_the_engine_timings_to_the_runner(self):
        root = RUN.parents[2]
        timings = "scripts/go-test-shards/engine-times.json"
        self.assertTrue(run.load_times(root / timings))
        for source in ("Makefile", ".github/workflows/ci.yml"):
            with self.subTest(source=source):
                lines = (root / source).read_text().replace("\\\n", " ").splitlines()
                commands = [line for line in lines if "scripts/go-test-shards/run.py" in line
                            and "--merge" not in line and "--check-manifests" not in line]
                self.assertTrue(commands)
                for command in commands:
                    self.assertIn("--times " + timings, command.split(" -- ")[0])


class ListTest(unittest.TestCase):
    def test_reads_tests_examples_and_fuzz_targets_but_not_benchmarks(self):
        out = "TestB\nTestA\nExampleX\nFuzzY\nBenchmarkZ\nok  \texample.com/p\t0.01s\n"
        self.assertEqual(run.parse_list(out), ["ExampleX", "FuzzY", "TestA", "TestB"])

    def test_a_line_that_is_no_test_name_is_refused(self):
        # A name glued to other output would otherwise be dropped, its test in no shard.
        with self.assertRaisesRegex(run.ShardError, "loading fixturesTestA"):
            run.parse_list("TestB\nloading fixturesTestA\nok  \texample.com/p\t0.01s\n")

    def test_the_package_summary_lines_go_prints_are_read_past(self):
        out = "TestA\n\nok  \texample.com/p\t(cached)\n"
        self.assertEqual(run.parse_list(out), ["TestA"])
        with self.assertRaises(run.ShardError):  # no names: refused as empty, not as a bad line
            run.parse_list("?   \texample.com/p\t[no test files]\n")

    def test_an_empty_listing_is_refused(self):
        with self.assertRaises(run.ShardError):
            run.parse_list("ok  \texample.com/p\t0.01s\n")


class PartitionTest(unittest.TestCase):
    def test_zero_second_ties_leave_no_empty_shard_to_run(self):
        names = ["TestA", "TestB", "TestC"]
        shards = run.partition(names, 3, {"TestA": 1, "TestB": 0, "TestC": 0})
        self.assertEqual(shards, [["TestA"], ["TestB", "TestC"]])
        run.check_partition(names, shards)

    def test_no_matching_times_balances_by_count(self):
        names = ["TestC", "TestB", "TestA"]
        for times in ({}, {"TestRemoved": 359}):
            with self.subTest(times=times):
                self.assertEqual(run.partition(names, 2, times), [["TestA", "TestC"], ["TestB"]])

    def test_new_tests_tie_with_the_ninth_of_ten_listed_times_despite_an_outlier(self):
        times = {f"Test{i}": Decimal(f"0.{i}") for i in range(1, 9)}
        times.update(TestSlow=359, TestMiddle=Decimal("0.9"))
        names = [*times, "TestZ", "TestA"]
        times["TestRemoved"] = 400
        self.assertEqual(run.partition(names, 2, times),
                         [["TestSlow"], ["TestA", "TestMiddle", "TestZ",
                                         "Test8", "Test7", "Test6", "Test5",
                                         "Test4", "Test3", "Test2", "Test1"]])

    def test_p90_counts_tied_times_and_rounds_up_to_rank_ten_of_eleven(self):
        tied = [f"TestSmall{i}" for i in range(9)]
        times = dict.fromkeys(tied, Decimal("0.1"))
        times.update(TestMiddle=Decimal("0.2"), TestSlow=359)
        names = [*times, "TestA", "TestZ"]
        for order in (names, names[::-1]):
            self.assertEqual(run.partition(order, 2, times),
                             [["TestSlow"], ["TestA", "TestMiddle", "TestZ", *tied]])

    def test_new_tests_tie_with_rank_eighteen_of_twenty_distinct_times(self):
        times = {f"TestMeasured{i}": i for i in range(1, 21)}
        first, second = run.partition([*times, "TestZ", "TestA"], 2, times)
        self.assertEqual(first[:2], ["TestMeasured20", "TestMeasured18"])
        self.assertEqual(second[:3], ["TestMeasured19", "TestA", "TestZ"])

    def test_new_tests_tie_with_the_only_measured_test(self):
        names = ["TestZ", "TestMiddle", "TestA"]
        self.assertEqual(run.partition(names, 2, {"TestMiddle": Decimal("0.25")}),
                         [["TestA", "TestZ"], ["TestMiddle"]])

    def test_new_tests_still_split_when_all_listed_times_are_zero(self):
        names = ["TestA", "TestB", "TestNewB", "TestNewC"]
        self.assertEqual(run.partition(names, 2, {"TestA": 0, "TestB": 0}),
                         [["TestNewB", "TestA", "TestB"], ["TestNewC"]])

    def test_zero_p90_defaults_to_one_second_even_with_a_positive_time(self):
        zeros = [f"TestZero{i}" for i in range(9)]
        times = dict.fromkeys(zeros, 0)
        times["TestMeasured"] = Decimal("0.5")
        self.assertEqual(run.partition([*times, "TestNew"], 2, times),
                         [["TestNew"], ["TestMeasured", *zeros]])

    def test_zero_p90_makes_new_tests_tie_with_a_one_second_measurement(self):
        zeros = [f"TestZero{i}" for i in range(9)]
        times = dict.fromkeys(zeros, 0)
        times["TestMeasured"] = Decimal(1)
        self.assertEqual(run.partition([*times, "TestZ", "TestA"], 2, times),
                         [["TestA", "TestZ"], ["TestMeasured", *zeros]])

    def test_longest_first_breaks_ties_by_name_then_shard_index(self):
        times = {"TestD": 0.2, "TestB": 0.1, "TestC": 0.15, "TestA": 0.15, "TestE": 0.05}
        for names in (list(times), sorted(times)):
            shards = run.partition(names, 2, times=times)
            self.assertEqual(shards, [["TestD", "TestB", "TestE"], ["TestA", "TestC"]])
            run.check_partition(names, shards)
            self.assertEqual(run.partition(names, 2), [["TestA", "TestC", "TestE"], ["TestB", "TestD"]])

    def test_every_test_falls_in_exactly_one_shard(self):
        names = [f"Test{i:03d}" for i in range(17)]
        shards = run.partition(names, 4)
        self.assertEqual(len(shards), 4)
        self.assertEqual(sorted(n for s in shards for n in s), names)
        run.check_partition(names, shards)

    def test_a_test_in_no_shard_is_reported(self):
        with self.assertRaisesRegex(run.ShardError, "TestC"):
            run.check_partition(["TestA", "TestB", "TestC"], [["TestA"], ["TestB"]])

    def test_a_test_in_two_shards_is_reported(self):
        with self.assertRaisesRegex(run.ShardError, "TestA"):
            run.check_partition(["TestA", "TestB"], [["TestA"], ["TestA", "TestB"]])

    def test_a_shard_naming_an_unlisted_test_is_reported(self):
        with self.assertRaisesRegex(run.ShardError, "TestGhost"):
            run.check_partition(["TestA"], [["TestA"], ["TestGhost"]])

    def test_an_empty_shard_is_refused(self):
        with self.assertRaises(run.ShardError):
            run.check_partition(["TestA"], [["TestA"], []])

    def test_more_shards_than_tests_leaves_none_empty(self):
        shards = run.partition(["TestA", "TestB"], 4)
        self.assertEqual(shards, [["TestA"], ["TestB"]])

    def test_the_run_pattern_matches_only_its_own_top_level_names(self):
        self.assertEqual(run.run_pattern(["TestA", "TestB"]), "^(TestA|TestB)$")


class MergeTest(unittest.TestCase):
    def write(self, d, name, text):
        p = Path(d) / name
        p.write_text(text)
        return p

    def test_counters_of_one_block_are_summed_and_others_kept(self):
        with tempfile.TemporaryDirectory() as d:
            a = self.write(d, "a", "mode: atomic\nx/a.go:1.1,2.2 1 0\nx/a.go:3.1,4.2 2 5\n")
            b = self.write(d, "b", "mode: atomic\nx/a.go:1.1,2.2 1 3\nx/a.go:3.1,4.2 2 0\n")
            c = self.write(d, "c", "mode: atomic\ny/b.go:1.1,2.2 1 1\n")
            out = Path(d) / "out"
            run.merge_profiles([a, b, c], out)
            self.assertEqual(out.read_text(),
                             "mode: atomic\nx/a.go:1.1,2.2 1 3\nx/a.go:3.1,4.2 2 5\ny/b.go:1.1,2.2 1 1\n")

    def test_profiles_of_different_modes_are_refused(self):
        with tempfile.TemporaryDirectory() as d:
            a = self.write(d, "a", "mode: atomic\n")
            b = self.write(d, "b", "mode: set\n")
            with self.assertRaises(run.ShardError):
                run.merge_profiles([a, b], Path(d) / "out")

    def test_a_missing_or_empty_profile_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            a = self.write(d, "a", "")
            with self.assertRaises(run.ShardError):
                run.merge_profiles([a], Path(d) / "out")

    def test_a_profile_that_does_not_exist_is_refused(self):
        with tempfile.TemporaryDirectory() as d:
            a = self.write(d, "a", "mode: atomic\nx/a.go:1.1,2.2 1 1\n")
            with self.assertRaisesRegex(run.ShardError, "absent"):
                run.merge_profiles([a, Path(d) / "absent"], Path(d) / "out")
            self.assertFalse((Path(d) / "out").exists())


class CheckManifestsTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.directory = Path(folder.name)
        for k in range(1, 5):
            path = self.manifest(k)
            path.parent.mkdir()
            path.write_text(json.dumps({"shards": 4, "selected": k,
                                        "partition": [["TestA"], ["TestB"], ["TestC"], ["TestD"]]}))

    def manifest(self, k):
        return self.directory / f"go-arm64-manifest-7-engine-{k}" / f"engine-{k}.json"

    def check(self, error=None):
        result = subprocess.run([sys.executable, RUN, "--shards", "4", "--check-manifests", self.directory,
                                 "--attempt", "7"], capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 1 if error else 0, result.stderr)
        if error:
            self.assertIn(error, result.stderr)

    def test_matching_manifests_need_no_profiles(self):
        self.check()

    def test_check_manifests_rejects_a_profile(self):
        result = subprocess.run([sys.executable, RUN, "--shards", "4", "--check-manifests", self.directory,
                                 "--attempt", "1", "--profile", "x"], capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("error: --check-manifests takes only --shards and --attempt", result.stderr)

    def test_individually_valid_partitions_can_leave_a_test_unrun(self):
        # Shard 2 also runs TestA and leaves TestB to shard 1, which already ran TestA.
        path = self.manifest(2)
        data = json.loads(path.read_text())
        data["partition"] = [["TestB"], ["TestA"], ["TestC"], ["TestD"]]
        path.write_text(json.dumps(data))
        self.assertEqual(run.read_partition(path, 4, 2), data["partition"])
        self.check("partition differs from shard 1")

    def test_missing_manifest(self):
        self.manifest(4).unlink()
        self.check("engine-4.json")

    def test_duplicate_selection(self):
        self.manifest(3).write_text(self.manifest(2).read_text())
        self.check("invalid manifest for shard 3/4")

    def test_previous_attempt_cannot_supply_a_missing_shard(self):
        self.manifest(1).parent.rename(self.directory / "go-arm64-manifest-6-engine-1")
        self.check("go-arm64-manifest-7-engine-1")


class MergeDirectoryTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.directory = Path(folder.name) / "profiles"
        self.directory.mkdir()
        self.out = Path(folder.name) / "merged.out"
        for name in ("rest", "engine-1", "engine-2"):
            self.artifact(name).mkdir()
            (self.artifact(name) / f"{name}.out").write_text(
                f"mode: atomic\n{name.split('-')[0]}.go:1.1,2.2 1 1\n")
        for k in (1, 2):
            self.manifest(k).write_text(json.dumps(
                {"shards": 2, "selected": k, "partition": [["TestA"], ["TestB"]]}))

    def artifact(self, name):
        return self.directory / f"go-profile-7-{name}"

    def manifest(self, k):
        return self.artifact(f"engine-{k}") / f"engine-{k}.json"

    def merge(self):
        return subprocess.run([sys.executable, RUN, "--shards", "2", "--merge", self.directory,
                               "--attempt", "7", "--profile", self.out], capture_output=True, text=True, timeout=10)

    def refused(self, message):
        result = self.merge()
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertIn(message, result.stderr)
        self.assertFalse(self.out.exists())

    def test_merge_requires_a_profile(self):
        result = subprocess.run([sys.executable, RUN, "--shards", "2", "--merge", self.directory,
                                 "--attempt", "1"], capture_output=True, text=True, timeout=10)
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("error: --profile is required for tests and --merge", result.stderr)

    def test_merge_sums_one_atomic_profile_per_runner(self):
        result = self.merge()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.out.read_text(), "mode: atomic\nrest.go:1.1,2.2 1 1\nengine.go:1.1,2.2 1 2\n")

    def test_merge_uses_the_partition_even_with_partial_timings(self):
        for k, times in ((1, {"TestA": 1.25}), (2, {})):
            path = self.manifest(k)
            manifest = json.loads(path.read_text())
            path.write_text(json.dumps(dict(manifest, times=times)))
        result = self.merge()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("engine.go:1.1,2.2 1 2", self.out.read_text())
        manifest["partition"][1] = ["TestC"]
        path.write_text(json.dumps(dict(manifest, times={"TestB": 3})))
        self.assertIn("partition differs", self.merge().stderr)

    def test_extra_artifact_cannot_overwrite_an_expected_profile(self):
        self.artifact("extra").mkdir()
        (self.artifact("extra") / "engine-2.out").write_text("mode: atomic\nx.go:1.1,2.2 1 9\n")
        self.refused("go-profile-7-extra")

    def test_missing_artifact_cannot_be_supplied_by_another_attempt(self):
        self.artifact("rest").rename(self.directory / "go-profile-6-rest")
        self.refused("go-profile-7-rest")

    def test_merge_requires_an_attempt_even_with_complete_flat_profiles(self):
        flat = self.directory.parent / "flat"
        flat.mkdir()
        for path in self.directory.glob("*/*.out"):
            path.rename(flat / path.name)
        with self.assertRaisesRegex(run.ShardError, "--attempt"):
            run.main(["--shards", "2", "--merge", str(flat), "--profile", str(self.out)])
        self.assertFalse(self.out.exists())

    def test_merge_requires_matching_partitions_and_one_selection_per_folder(self):
        path = self.manifest(2)
        manifest = json.loads(path.read_text())
        for change in ({"partition": [["TestA", "TestC"], ["TestB"]]},
                       {"selected": 1}, {"shards": 3}):
            with self.subTest(change=change):
                path.write_text(json.dumps(dict(manifest, **change)))
                self.refused("engine-2.json")

    def test_merge_refuses_a_partition_that_runs_a_test_twice(self):
        for partition in ([["TestA"], ["TestA"]], [["TestA", "TestA"], ["TestB"]]):
            with self.subTest(partition=partition):
                for k in (1, 2):
                    self.manifest(k).write_text(json.dumps({"shards": 2, "selected": k, "partition": partition}))
                self.refused("TestA")

    def test_merge_refuses_a_manifest_with_a_repeated_key(self):
        text = '{"shards": 2, "selected": 1, "selected": 2, "partition": [["TestA"], ["TestB"]]}'
        self.manifest(2).write_text(text)
        self.refused("engine-2.json")

    def test_merge_requires_every_manifest(self):
        self.manifest(2).unlink()
        self.refused("engine-2.json")

    def test_extra_file_in_an_artifact_is_refused(self):
        (self.artifact("rest") / "extra").touch()
        self.refused("extra")

    def test_profile_in_the_wrong_artifact_is_refused(self):
        (self.artifact("rest") / "rest.out").rename(self.artifact("engine-1") / "rest.out")
        self.refused("rest.out")

    def test_missing_profile_is_refused(self):
        (self.artifact("engine-2") / "engine-2.out").unlink()
        self.refused("engine-2.out")

    def test_merge_refuses_empty_and_header_only_profiles(self):
        for contents in ("", "mode: atomic\n", "mode: atomic\n  \n"):
            with self.subTest(contents=contents):
                (self.artifact("rest") / "rest.out").write_text(contents)
                self.refused("rest.out")

    def test_merge_refuses_wrong_mode_even_when_all_agree(self):
        for path in self.directory.glob("*/*.out"):
            path.write_text("mode: set\nx.go:1.1,2.2 1 1\n")
        self.refused("atomic")


class ParallelismTest(unittest.TestCase):
    def test_the_other_packages_get_the_processors_the_shards_leave(self):
        self.assertEqual(run.rest_parallelism(8, 4), 4)
        self.assertEqual(run.rest_parallelism(10, 4), 6)

    def test_at_least_two_build_or_test_actions_run_at_a_time(self):
        # -p bounds build actions too: at one, every other package would compile and test one at a time.
        self.assertEqual(run.rest_parallelism(4, 4), 2)
        self.assertEqual(run.rest_parallelism(2, 4), 2)
        self.assertEqual(run.rest_parallelism(None, 4), 2)


class RunJobsTest(unittest.TestCase):
    def test_a_job_that_cannot_start_fails_with_its_reason_and_the_others_still_run(self):
        with tempfile.TemporaryDirectory() as d:
            ok = run.Job("fine", None, [sys.executable, "-c", "print('ran fine')"])
            broken = run.Job("broken", None, [str(Path(d) / "no-such-program")])
            run.run_jobs([broken, ok], d)
            self.assertIsNone(ok.problem)
            self.assertIn("ran fine", ok.output)
            self.assertRegex(broken.problem, "no-such-program")

    def test_a_job_exiting_non_zero_is_a_failure_and_its_output_kept(self):
        with tempfile.TemporaryDirectory() as d:
            job = run.Job("bad", None, [sys.executable, "-c", "import sys; print('out'); sys.stderr.write('err'); sys.exit(3)"])
            run.run_jobs([job], d)
            self.assertRegex(job.problem, "exit status 3")
            self.assertIn("out", job.output)
            self.assertIn("err", job.output)

    def test_a_listing_keeps_its_stderr_out_of_the_names_and_prints_only_on_failure(self):
        with tempfile.TemporaryDirectory() as d:
            code = "import sys; print('TestA'); sys.stderr.write('ld: warning: something\\n')"
            job = run.Job("list", None, [sys.executable, "-c", code], listing=True)
            with mock.patch("sys.stdout", new_callable=io.StringIO) as out:
                run.run_jobs([job], d)
            self.assertIsNone(job.problem)
            self.assertEqual(run.parse_list(job.output), ["TestA"])
            self.assertEqual(out.getvalue(), "")
            failing = run.Job("list", None, [sys.executable, "-c", code + "; sys.exit(2)"], listing=True)
            with mock.patch("sys.stdout", new_callable=io.StringIO) as out:
                run.run_jobs([failing], d)
            self.assertIn("ld: warning: something", out.getvalue())

    def test_a_signal_recorded_after_the_last_sweep_still_fails_the_run(self):
        self.addCleanup(run.INTERRUPTED.clear)
        with tempfile.TemporaryDirectory() as d:
            job = run.Job("last", None, [sys.executable, "-c", "pass"])

            class Ended:  # ends, and a signal arrives in the same sweep, after its check
                returncode = 0

                def poll(self):
                    run.interrupted(signal.SIGTERM, None)
                    return 0

            def start(folder, index):
                job.path = Path(folder) / "job.log"
                job.path.write_text("")
                job.path.with_suffix(".err").write_text("")
                job.process = Ended()

            job.start = start
            with mock.patch("sys.stdout", new_callable=io.StringIO):
                with self.assertRaises(SystemExit) as raised:
                    run.run_jobs([job], d)
            self.assertEqual(raised.exception.code, 128 + signal.SIGTERM)


# A stand-in for go, first on PATH in the runner's environment: it records each invocation's arguments as one
# JSON line in STANDIN_LOG and behaves as its environment asks. STANDIN_FAIL, STANDIN_NO_PROFILE and STANDIN_HANG
# each name a substring of the invocation's target: "rest" for the other packages, or a shard's -run pattern.
STANDIN = """#!{python}
import json, os, signal, sys, time
args = sys.argv[1:]
with open(os.environ["STANDIN_LOG"], "a") as log:
    log.write(json.dumps(args) + "\\n")
if args[0] == "env" and args[-1] == "GOFLAGS":
    if os.environ.get("STANDIN_ENV_FAIL"):
        sys.stderr.write("go: cannot read the go env file\\n")
        sys.exit(1)
    # STANDIN_GOENV stands for a GOFLAGS the go env file sets.
    print(os.environ.get("GOFLAGS") or os.environ.get("STANDIN_GOENV", ""))
    sys.exit(0)
if "STANDIN_EXPECT_GOFLAGS" in os.environ:
    expected = os.environ["STANDIN_EXPECT_GOFLAGS"]
    actual = os.environ.get("GOFLAGS")
    if actual != expected:
        sys.exit("expected GOFLAGS %r, got %r" % (expected, actual))
if args[0] == "list":
    if os.environ.get("STANDIN_LIST_FAIL"):
        sys.stderr.write("go: cannot list: exploded\\n")
        sys.exit(1)
    packages = {{"./cmd/engine": "example.com/m/cmd/engine", "./a": "example.com/m/a"}}
    print(packages.get(args[1], "example.com/m/a\\nexample.com/m/cmd/engine"))
    sys.exit(0)
if "-list" in args:
    print("TestA\\nTestB\\nTestC\\nBenchmarkD\\nok  \\texample.com/m/cmd/engine\\t0.01s")
    sys.exit(0)
target = args[args.index("-run") + 1] if "-run" in args else "rest"
def wanted(name):
    value = os.environ.get(name)
    return bool(value) and value in target
if wanted("STANDIN_HANG"):
    folder = os.environ["STANDIN_DIR"]
    def ended(signum, frame):
        open(os.path.join(folder, "%d.terminated" % os.getpid()), "w").close()
        sys.exit(143)
    signal.signal(signal.SIGTERM, ended)
    open(os.path.join(folder, "%d.started" % os.getpid()), "w").close()
    time.sleep(30)  # a backstop: the test fails, and nothing lingers, if no TERM comes
    sys.exit(0)
if not wanted("STANDIN_NO_PROFILE"):
    profile = next(a.split("=", 1)[1] for a in args if a.startswith("-coverprofile="))
    with open(profile, "w") as out:
        out.write("mode: atomic\\n%s.go:1.1,2.2 1 1\\n" % ("rest" if target == "rest" else "engine"))
if "-json" in args and "STANDIN_EVENTS" in os.environ:
    sys.stdout.write(os.environ["STANDIN_EVENTS"])
else:
    print("ok  \\t" + target)
sys.exit(1 if wanted("STANDIN_FAIL") else 0)
"""

FLAGS = ["-race", "-timeout", "20m", "-covermode=atomic"]


class MainTest(unittest.TestCase):
    """run.py itself, run as make runs it, with a stand-in go."""

    def setUp(self):
        self.dir = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.dir, ignore_errors=True)
        (self.dir / "bin").mkdir()
        go = self.dir / "bin" / "go"
        go.write_text(STANDIN.format(python=sys.executable))
        go.chmod(0o755)
        self.log = self.dir / "log"
        self.profile = self.dir / "coverage.out"

    def env(self, **extra):
        env = os.environ.copy()
        env.pop("GITHUB_ACTIONS", None)
        env.pop("GITHUB_STEP_SUMMARY", None)
        env.pop("GOFLAGS", None)
        return dict(env, PATH=str(self.dir / "bin") + os.pathsep + os.environ["PATH"],
                    STANDIN_LOG=str(self.log), STANDIN_DIR=str(self.dir), **extra)

    def command(self, shards=2, times=None, select=None, package="./cmd/engine", flags=FLAGS):
        options = [] if times is None else ["--times", str(times)]
        if select is not None:
            options.extend(["--select", str(select)])
        return [sys.executable, str(RUN), "--shards", str(shards), "--shard-package", package,
                "--profile", str(self.profile), *options, "--", *flags]

    def run_main(self, shards=2, times=None, select=None, flags=FLAGS, **extra):
        return subprocess.run(self.command(shards, times, select, flags=flags), cwd=self.dir, env=self.env(**extra),
                              text=True, capture_output=True, timeout=60)

    def invocations(self):
        return [json.loads(line) for line in self.log.read_text().splitlines()]

    def timed_run(self, select, seconds, times=None, package="./cmd/engine", **extra):
        # Each run starts without an earlier run's profile or manifests.
        for old in (self.profile, *self.dir.glob("engine-*.json")):
            old.unlink(missing_ok=True)
        args = self.command(select=select, times=times, package=package)[2:]
        finish = run.Job.finish
        clock = mock.Mock(wraps=time)
        clock.monotonic.return_value = 0

        def advance_and_finish(job):
            clock.monotonic.return_value += 900 if job.listing else seconds
            finish(job)

        with (mock.patch.dict(os.environ, self.env(**extra), clear=True), mock.patch.object(signal, "signal"),
              mock.patch.object(run, "time", clock), mock.patch.object(run.Job, "finish", advance_and_finish),
              mock.patch("sys.stdout", new_callable=io.StringIO) as out,
              mock.patch("sys.stderr", new_callable=io.StringIO) as err):
            status = run.main(args)
        return subprocess.CompletedProcess(args, status, out.getvalue(), err.getvalue())

    def assert_warned(self, result, shard, minutes, before=""):
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, before +
                         f"warning: shard {shard} took {minutes}m (warn above 12m, fail above 14m): "
                         "rebalance engine-times.json or split the slow test\n")
        self.assertIn("engine.go:1.1,2.2 1 1", self.profile.read_text())
        self.assertTrue((self.dir / f"engine-{shard}.json").exists())

    def assert_failed_budget(self, result, shard, minutes, before=""):
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stderr, before +
                         f"FAIL: shard {shard} took {minutes}m (warn above 12m, fail above 14m): "
                         "rebalance engine-times.json or split the slow test\n")
        self.assertFalse(self.profile.exists())
        self.assertFalse((self.dir / f"engine-{shard}.json").exists())

    def test_shard_budget_excludes_listing_and_allows_exactly_twelve_minutes(self):
        result = self.timed_run(1, 720)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertTrue((self.dir / "engine-1.json").exists())

    def test_shard_between_twelve_and_fourteen_minutes_warns_and_keeps_its_artifacts(self):
        self.assert_warned(self.timed_run(2, 754), 2, "12.6")

    def test_actions_annotates_a_slow_shard_as_a_warning(self):
        result = self.timed_run(2, 754, GITHUB_ACTIONS="true")
        self.assert_warned(result, 2, "12.6")
        self.assertEqual([line for line in result.stdout.splitlines() if line.startswith("::")],
                         ["::warning::" + result.stderr.removeprefix("warning: ").rstrip()])

    def test_actions_annotates_a_budget_failure_as_an_error(self):
        result = self.timed_run(2, 960.1, GITHUB_ACTIONS="true")
        self.assert_failed_budget(result, 2, "16.1")
        self.assertEqual([line for line in result.stdout.splitlines() if line.startswith("::")],
                         ["::error::" + result.stderr.removeprefix("FAIL: ").rstrip()])

    def test_no_budget_annotation_off_actions(self):
        result = self.timed_run(2, 754)
        self.assert_warned(result, 2, "12.6")
        self.assertNotIn("::", result.stdout)

    def test_budget_messages_append_to_the_step_summary(self):
        summary = self.dir / "summary.md"
        summary.write_text("Earlier step output\n")
        warning = self.timed_run(2, 754, GITHUB_STEP_SUMMARY=str(summary))
        self.assertNotIn("::", warning.stdout)
        failure = self.timed_run(1, 900, GITHUB_ACTIONS="true", GITHUB_STEP_SUMMARY=str(summary))
        self.assertEqual(summary.read_text(), f"Earlier step output\n- {warning.stderr}- {failure.stderr}")

    def test_unwritable_step_summary_keeps_the_shard_passing(self):
        result = self.timed_run(2, 754, GITHUB_ACTIONS="true", GITHUB_STEP_SUMMARY=str(self.dir))
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("::warning::shard 2 took 12.6m", result.stdout)
        self.assertIn("cannot append to GITHUB_STEP_SUMMARY", result.stderr)

    def test_budget_annotation_escapes_workflow_command_data(self):
        with (mock.patch("sys.stdout", new_callable=io.StringIO) as out,
              mock.patch("sys.stderr", new_callable=io.StringIO)):
            run.report_budget("100%\r\n::error::text", failed=False, env={"GITHUB_ACTIONS": "true"})
        self.assertEqual(out.getvalue(), "::warning::100%25%0D%0A::error::text\n")

    def test_shard_warning_rounds_an_overrun_up_so_it_never_reads_as_within_budget(self):
        self.assert_warned(self.timed_run(1, 720.1), 1, "12.1")

    def test_shard_of_exactly_fourteen_minutes_only_warns(self):
        self.assert_warned(self.timed_run(1, 840), 1, "14.0")

    def test_shard_over_fourteen_minutes_fails_with_rebalance_message_and_no_artifacts(self):
        for seconds, minutes in [(840.1, "14.1"), (900, "15.0"), (960, "16.0"), (960.1, "16.1"), (1000, "16.7")]:
            with self.subTest(seconds=seconds):
                self.assert_failed_budget(self.timed_run(2, seconds), 2, minutes)

    def test_shard_budget_holds_with_empty_or_missing_timings(self):
        empty = self.dir / "empty-times.json"
        empty.write_text("{}")
        missing = "go-test-shards: warning: missing timings for TestA, TestB, TestC\n"
        self.assert_warned(self.timed_run(1, 800, times=empty), 1, "13.4", missing)
        self.assert_failed_budget(self.timed_run(2, 1020, times=empty), 2, "17.0", missing)
        self.assert_failed_budget(self.timed_run(2, 1020), 2, "17.0")

    def test_rest_has_no_shard_budget(self):
        result = self.timed_run("rest", 900)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")

    def test_budget_applies_only_to_a_cmd_engine_shard(self):
        result = self.timed_run(2, 900, package="./a")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertTrue((self.dir / "engine-2.json").exists())

    def test_unsafe_or_incomplete_flags_fail_before_any_go_command(self):
        for flag in ("-args", "--args", "-c", "--c", "-c=true", "--c=1", "-n", "--n", "-n=true", "--n=1",
                     "-skip", "--test.run", "-test.count",
                     "--timeout", "-tags", "-covermode", "-p", "-exec", "-blockprofilerate"):
            with (self.subTest(flag=flag), mock.patch.object(run, "go", side_effect=self.fail),
                  mock.patch.object(signal, "signal")):
                args = self.command(select="all", flags=[*FLAGS, flag])[2:]
                with self.assertRaises(run.ShardError) as error:
                    run.main(args)
                self.assertIn(flag, str(error.exception))
                if flag in ("-skip", "-tags"):
                    self.assertIn("requires a value", str(error.exception))

    def test_flags_that_would_skip_the_shards_tests_fail_before_any_go_command(self):
        # Each would pass a shard without running its own tests, or name a bool
        # flag as value-taking (docs/development.md, "Sharded Go tests").
        for extra, named in ((["-bench", "x", "--"], "--"), (["./other"], "./other"),
                             (["-bench", "x", "./other"], "./other"), (["-run", "TestZ"], "-run"),
                             (["-test.run=TestZ"], "-test.run"), (["-list", "."], "-list"),
                             (["--test.list=."], "--test.list"), (["-count=0"], "-count"),
                             (["-count", "0"], "-count"), (["-test.count=-1"], "-test.count"),
                             (["-buildvcs", "-skip"], "-skip"), (["-count=08"], "-count"),
                             (["-test.count", " 2"], "-test.count"), (["-count=2\n"], "-count"),
                             (["-count=２"], "-count"), (["--count=9223372036854775808"], "-count"),
                             (["-count=0x8000000000000000"], "-count"),
                             (["-exec", "true"], "-exec"), (["--exec=true"], "--exec"),
                             (["-toolexec=true"], "-toolexec"), (["--toolexec", "true"], "--toolexec"),
                             (["--test.exec=true"], "--test.exec"), (["-test.toolexec=true"], "-test.toolexec"),
                             (["-update"], "-update"), (["--unknown=1"], "--unknown"),
                             (["-test.paniconexit0"], "-test.paniconexit0"), (["-test.race"], "-test.race"),
                             (["--c="], "--c"), (["-c=bogus"], "-c"), (["-c=fALse"], "-c"),
                             (["-json=2"], "-json"), (["-test.v=no"], "-test.v"),
                             (["--race=TrUe"], "--race"), (["-short="], "-short"),
                             (["-"], "-"), (["-=x"], "-=x"), (["--=x"], "--=x"), (["---x"], "---x"),
                             (["-C", "../other"], "-C"), (["-C=../other"], "-C=../other"), (["--C=x"], "--C=x")):
            with self.subTest(extra=extra), mock.patch.object(run, "go") as go, \
                    mock.patch.object(signal, "signal"):
                args = self.command(select=1, flags=[*FLAGS, *extra])[2:]
                with self.assertRaises(run.ShardError) as error:
                    run.main(args)
                go.assert_not_called()
                self.assertIn(named, str(error.exception))

    def test_ci_refuses_skip_before_listing(self):
        for select in ("rest", 1):
            for flags, env in ((["-skip", "."], {}), (["--test.skip=TestA"], {}),
                               ([], {"GOFLAGS": "--skip=."}), ([], {"STANDIN_GOENV": "-test.skip=."})):
                with self.subTest(select=select, flags=flags, env=env):
                    self.log.unlink(missing_ok=True)
                    result = self.run_main(select=select, flags=flags, **env)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("skip", result.stderr)
                    if "STANDIN_GOENV" in env:
                        self.assertEqual([args[0] for args in self.invocations()], ["env"])
                    else:
                        self.assertFalse(self.log.exists())

    def test_ci_refuses_short_overlays_and_build_tag_changes_before_listing(self):
        # -short skips testing.Short() tests. With overlays or extra build tags, every shard
        # can agree on a smaller test list (docs/development.md, "Sharded Go tests").
        for select in ("rest", 1):
            for flags, env, named in ((["-short"], {}, "short"), (["--test.short=true"], {}, "short"),
                                      (["-test.short=1"], {}, "short"), ([], {"GOFLAGS": "--short"}, "short"),
                                      ([], {"STANDIN_GOENV": "-test.short=T"}, "short"),
                                      (["-overlay", "o.json"], {}, "overlay"), (["--overlay=o.json"], {}, "overlay"),
                                      ([], {"GOFLAGS": "-overlay=o.json"}, "overlay"),
                                      ([], {"STANDIN_GOENV": "--overlay=o.json"}, "overlay"),
                                      (["-tags", "x"], {}, "tags"), (["--tags=x"], {}, "tags"),
                                      ([], {"GOFLAGS": "-tags=x"}, "tags"),
                                      ([], {"STANDIN_GOENV": "--tags=x"}, "tags"),
                                      (["-asan"], {}, "asan"), ([], {"GOFLAGS": "--asan=true"}, "asan"),
                                      ([], {"STANDIN_GOENV": "-asan=1"}, "asan"),
                                      (["-msan"], {}, "msan"), ([], {"GOFLAGS": "-msan=1"}, "msan"),
                                      ([], {"STANDIN_GOENV": "--msan=true"}, "msan"),
                                      (["-compiler", "gc"], {}, "compiler"), (["-compiler=gccgo"], {}, "compiler"),
                                      ([], {"GOFLAGS": "--compiler=gccgo"}, "compiler"),
                                      ([], {"STANDIN_GOENV": "-compiler=gc"}, "compiler")):
                with self.subTest(select=select, flags=flags, env=env):
                    self.log.unlink(missing_ok=True)
                    result = self.run_main(select=select, flags=flags, **env)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn(named, result.stderr)
                    if named != "short":
                        self.assertIn("could drop checked-in test files in CI", result.stderr)
                    if "STANDIN_GOENV" in env:
                        self.assertEqual([args[0] for args in self.invocations()], ["env"])
                    else:
                        self.assertFalse(self.log.exists())

    def test_ci_accepts_race_with_short_and_sanitizers_explicitly_false(self):
        for select in ("rest", 1):
            with self.subTest(select=select):
                result = self.run_main(select=select, flags=[*FLAGS, "-short=false", "--test.short=0",
                                                            "-asan=false", "--msan=0"])
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_unsafe_goflags_fail_before_any_go_command(self):
        for flag in ("-count=0", "--test.count=-1", "-run=TestZ", "-test.list=.", "-c", "--n=true", "--args",
                     "-exec=true", "--toolexec=true", "-update", "-race=no", "-json", "--v=false",
                     "-test.v", "-skip -count=0", "-C=../other", "-count=1\u00a0", "-c=false\v",
                     "-count=1\x1c"):
            with (self.subTest(flag=flag), mock.patch.dict(os.environ, GOFLAGS="-p=2\t" + flag),
                  mock.patch.object(run, "go", side_effect=self.fail), mock.patch.object(signal, "signal")):
                with self.assertRaises(run.ShardError) as error:
                    run.main(self.command(select="rest")[2:])
                self.assertIn("GOFLAGS", str(error.exception))

    def test_goflags_from_the_go_env_file_fail_before_go_list(self):
        # cmd/go reads GOFLAGS from the go env file too (docs/development.md, "Sharded Go tests").
        for select in ("all", "rest", 1):
            for value in ("-count=0", "-c=false\v", "-n"):
                with self.subTest(select=select, value=value):
                    self.log.unlink(missing_ok=True)
                    result = self.run_main(select=select, STANDIN_GOENV=value)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("GOFLAGS", result.stderr)
                    self.assertEqual([args[0] for args in self.invocations()], ["env"])

    def test_goflags_rejects_other_whitespace_and_controls_in_flag_values(self):
        for source in ("GOFLAGS", "STANDIN_GOENV"):
            for value in ("-bench=foo\u00a0bar", "-tags=foo\x01bar"):
                with self.subTest(source=source, value=value):
                    self.log.unlink(missing_ok=True)
                    result = self.run_main(select="rest", **{source: value})
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("does not split on", result.stderr)
                    if source == "GOFLAGS":
                        self.assertFalse(self.log.exists())
                    else:
                        self.assertEqual([args[0] for args in self.invocations()], ["env"])

    def test_each_go_separator_splits_goflags(self):
        for separator in (" ", "\t", "\n", "\r"):
            with self.subTest(separator=separator):
                output_flags = {}
                run.check_goflags("-tags=foo" + separator + "-bench=bar", output_flags)
                self.assertEqual(output_flags, {"bench": "bar"})

    def test_the_go_env_lookup_overrides_go_envs_own_flags(self):
        # cmd/go applies GOFLAGS to go env itself, and command-line flags override it
        # (docs/development.md, "Sharded Go tests"), so the lookup can only read.
        result = self.run_main(select="rest")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(self.invocations()[0],
                         ["env", "-u=false", "-w=false", "-json=false", "-changed=false", "GOFLAGS"])

    def test_a_failing_go_env_lookup_fails_before_go_list(self):
        result = self.run_main(select="rest", STANDIN_ENV_FAIL="1")
        self.assertNotEqual(result.returncode, 0)
        self.assertEqual([args[0] for args in self.invocations()], ["env"])

    def test_every_go_command_after_lookup_gets_the_validated_goflags(self):
        for select in ("all", "rest", 1):
            for saved in ("-p=2\t-trimpath", ""):
                with self.subTest(select=select, saved=saved):
                    result = self.run_main(select=select, STANDIN_GOENV=saved, STANDIN_EXPECT_GOFLAGS=saved or " ")
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_supported_goflags_pass(self):
        result = self.run_main(select="all", GOFLAGS="-p=2 -count=2 -trimpath -skip=-v -compiler=gc")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_go_boolean_flags_and_explicit_values(self):
        flags = ["-a", "-x", "-race", "-msan", "-asan", "-cover", "-trimpath", "-work",
                 "-linkshared", "-buildvcs", "-modcacherw", "-short", "-failfast", "-benchmem",
                 "-fullpath", "-artifacts", "-test.short", "-test.failfast", "-test.benchmem",
                 "-test.fullpath", "-test.artifacts"]
        self.assertEqual(run.validate_flags(flags), flags)
        for value in ("0", "f", "F", "FALSE", "false", "False"):
            flags = ["-c=" + value, "--n=" + value]
            self.assertEqual(run.validate_flags(flags), flags)
        for value in ("1", "t", "T", "TRUE", "true", "True"):
            self.assertEqual(run.validate_flags(["-race=" + value]), ["-race=" + value])
            for flag in ("-c", "-n"):
                with self.subTest(flag=flag, value=value), self.assertRaises(run.ShardError):
                    run.validate_flags([flag + "=" + value])

    def test_listing_drops_every_spelling_of_json_and_v(self):
        result = self.run_main(select=1, flags=["--json", "-json=true", "--v", "-v=true", "-test.v", "-bench", "x"])
        self.assertEqual(result.returncode, 0, result.stderr)
        listing, = [args for args in self.invocations() if "-list" in args]
        self.assertEqual(listing[1:-4], ["-bench", "x"])
        shard, = [args for args in self.invocations() if "-run" in args]
        self.assertEqual(shard[2:9], ["--json", "-json=true", "--v", "-v=true", "-test.v", "-bench", "x"])

    def test_go_integer_counts_of_at_least_one_pass(self):
        for count in ("+2", "0x2", "1_0", "03", "0_7", "0b_1", "9223372036854775807"):
            with self.subTest(count=count):
                self.log.unlink(missing_ok=True)
                result = self.run_main(select=1, flags=["-count=" + count])
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_listing_keeps_flag_values_that_look_like_output_flags(self):
        result = self.run_main(select="all", flags=["-v", "-skip", "-json", "-json", "--test.skip", "-v",
                                                    "-tags", "-json"])
        self.assertEqual(result.returncode, 0, result.stderr)
        listing, = [args for args in self.invocations() if "-list" in args]
        self.assertEqual(listing[1:-4], ["-skip", "-json", "--test.skip", "-v", "-tags", "-json"])

    def test_a_selected_shard_runs_its_tests_even_with_a_cached_result(self):
        # -count=1 comes first, where no caller flag can take it as a value; a
        # caller's own count comes later and wins.
        for extra in ([], ["-count=3"], ["-count", "2"], ["-test.count=4"], ["-outputdir", "count"],
                      ["-bench", "-count=2"], ["-buildvcs", "-bench", "-count=2"], ["-bench", "--"],
                      ["--bench", "-c"], ["-test.bench", "--args"], ["--test.bench", "-args"]):
            with self.subTest(extra=extra):
                self.log.unlink(missing_ok=True)
                result = self.run_main(select=1, flags=[*FLAGS, *extra])
                self.assertEqual(result.returncode, 0, result.stderr)
                shard = [args for args in self.invocations() if "-run" in args]
                self.assertEqual(len(shard), 1)
                profile, = [arg for arg in shard[0] if arg.startswith("-coverprofile=")]
                self.assertEqual(shard[0], ["test", "-count=1", *FLAGS, *extra, "-json", profile,
                                            "-run", "^(TestA|TestC)$", "./cmd/engine"])

    def test_all_leaves_the_count_to_the_caller(self):
        result = self.run_main()
        self.assertEqual(result.returncode, 0, result.stderr)
        for args in self.invocations():
            self.assertFalse(any(arg.startswith("-count") for arg in args), args)

    def test_slow_failing_shard_keeps_go_test_exit_status(self):
        result = self.timed_run(2, 900, STANDIN_FAIL="TestB")
        self.assertEqual(result.returncode, 1)
        self.assertIn("exit status 1", result.stdout)
        self.assertIn("FAIL: ./cmd/engine shard 2/2", result.stderr)
        self.assertFalse(self.profile.exists())

    def test_all_merges_coverage_even_when_shards_exceed_the_ci_budget(self):
        result = self.timed_run("all", 900)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        self.assertIn("engine.go:1.1,2.2 1 2", self.profile.read_text())

    def test_all_reports_a_failing_shard_without_a_rebalance_message(self):
        result = self.timed_run("all", 900, STANDIN_FAIL="TestB")
        self.assertEqual(result.returncode, 1)
        self.assertIn("FAIL: ./cmd/engine shard 2/2", result.stderr)
        self.assertNotIn("rebalance engine-times.json", result.stderr)
        self.assertFalse(self.profile.exists())

    def test_rest_skips_even_the_engine_listing(self):
        result = self.run_main(select="rest")
        self.assertEqual(result.returncode, 0, result.stderr)
        tests = [args for args in self.invocations() if args[0] == "test"]
        self.assertEqual(len(tests), 1)
        self.assertEqual(tests[0][-1], "example.com/m/a")
        # A restored test cache must not pass the rest job unrun (docs/development.md, "Sharded Go tests").
        self.assertEqual(tests[0][1], "-count=1")
        self.assertFalse(any("engine" in arg for arg in tests[0]))
        self.assertEqual(self.profile.read_text(), "mode: atomic\nrest.go:1.1,2.2 1 1\n")

    def test_single_shard_matches_the_full_timed_partition(self):
        times = self.dir / "times.json"
        times.write_text('{"TestA": 1, "TestB": 2, "TestC": 5}')
        full = self.run_main(times=times)
        self.assertEqual(full.returncode, 0, full.stderr)
        for k, pattern in enumerate(("^(TestC)$", "^(TestB|TestA)$"), 1):
            with self.subTest(shard=k):
                self.assertIn(pattern, full.stdout)
                self.log.unlink(missing_ok=True)
                result = self.run_main(times=times, select=k)
                self.assertEqual(result.returncode, 0, result.stderr)
                tests = [args for args in self.invocations() if args[0] == "test" and "-list" not in args]
                self.assertEqual(len(tests), 1)
                self.assertEqual(tests[0][-3:], ["-run", pattern, "./cmd/engine"])
                self.assertIn(f"shard {k}/2", result.stdout)
                self.assertEqual(self.profile.read_text(), "mode: atomic\nengine.go:1.1,2.2 1 1\n")
                self.assertEqual(json.loads((self.profile.parent / f"engine-{k}.json").read_text()),
                                 {"shards": 2, "selected": k, "partition": [["TestC"], ["TestB", "TestA"]],
                                  "times": {}})

    def test_shard_records_only_its_own_top_level_events_and_keeps_the_summary(self):
        summary = "ok  \texample.com/m/cmd/engine\t1.256s\tcoverage: 12.0% of statements\n"
        events = ('ld: warning\n'
                  '{"Action":"build-output","Output":"linker warning\\n"}\n'
                  '{"Action":"output","Test":"TestA","Output":"=== RUN   TestA\\n"}\n'
                  '{"Action":"pass","Test":"TestA/sub","Elapsed":1}\n'
                  '{"Action":"pass","Test":"TestA","Elapsed":1.25}\n'
                  '{"Action":"skip","Test":"TestC","Elapsed":0}\n'
                  '{"Action":"pass","Test":"TestB","Elapsed":3}\n'
                  '{"Action":"output","Output":"PASS\\n"}\n'
                  + json.dumps({"Action": "output", "Output": summary}) + '\n'
                  '{"Action":"pass","Elapsed":1.256}\n')
        result = self.run_main(select=1, STANDIN_EVENTS=events)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stdout, "=== ./cmd/engine shard 1/2 (2 tests)\nld: warning\nlinker warning\n" + summary)
        data = json.loads((self.dir / "engine-1.json").read_text())
        self.assertEqual(data["times"], {"TestA": 1.25, "TestC": 0})

    def test_shard_omits_repeated_invalid_and_missing_measurements(self):
        for value in (None, True, "1", -1, float("nan"), float("inf")):
            with self.subTest(value=value):
                events = ('{"Action":"pass","Test":"TestA","Elapsed":1}\n'
                          '{"Action":"pass","Test":"TestA","Elapsed":2}\n'
                          '{"Action":"pass","Test":"TestA","Elapsed":3}\n'
                          '{"Action":"fail","Test":"TestB","Elapsed":0.45}\n'
                          + json.dumps({"Action": "pass", "Test": "TestC", "Elapsed": value}) + '\n')
                result = self.run_main(shards=1, select=1, STANDIN_EVENTS=events)
                self.assertEqual(result.returncode, 0, result.stderr)
                data = json.loads((self.dir / "engine-1.json").read_text())
                self.assertEqual(data["times"], {"TestB": 0.45})

    def test_selected_shard_keeps_explicit_json_verbose_or_benchmark_output(self):
        events = ('{"Action":"output","Test":"TestB","Output":"=== RUN   TestB\\n"}\n'
                  '{"Action":"output","Test":"BenchmarkD","Output":"BenchmarkD-2  42  10 ns/op\\n"}\n'
                  '{"Action":"pass","Test":"TestB","Elapsed":2}\n')
        full = "=== RUN   TestB\nBenchmarkD-2  42  10 ns/op\n"
        for flags, want in ((["-json", "-bench=."], events), (["--test.v", "-outputdir", "-json"], full),
                            (["-v=false", "--test.v=T"], full), (["-bench", "."], full),
                            (["--test.bench=BenchmarkD"], full), (["-test.bench", "-v"], full),
                            (["-bench=.", "--test.bench=", "-v", "-test.v=0"], "")):
            with self.subTest(flags=flags):
                result = self.run_main(select=2, flags=flags, STANDIN_EVENTS=events)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(result.stdout, "=== ./cmd/engine shard 2/2 (1 tests)\n" + want)
                self.assertEqual(json.loads((self.dir / "engine-2.json").read_text())["times"], {"TestB": 2})

    def test_command_line_bench_overrides_goflags(self):
        events = '{"Action":"output","Output":"benchmark output\\n"}\n'
        for source in ("GOFLAGS", "STANDIN_GOENV"):
            for flags, want in (([], "benchmark output\n"), (["-bench="], "")):
                with self.subTest(source=source, flags=flags):
                    result = self.run_main(select=2, flags=flags, STANDIN_EVENTS=events,
                                           **{source: "--test.bench=."})
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertEqual(result.stdout, "=== ./cmd/engine shard 2/2 (1 tests)\n" + want)

    def test_shard_failure_keeps_diagnostics_and_writes_no_manifest(self):
        events = ('{"Action":"build-output","Output":"linker warning\\n"}\n'
                  '{"Action":"output","Test":"TestA","Output":"WARNING: DATA RACE\\n"}\n'
                  '{"Action":"pass","Test":"TestA","Elapsed":1}\n'
                  '{"Action":"output","Test":"TestB","Output":"=== RUN   TestB\\n","OutputType":"frame"}\n'
                  'plain stderr\n'
                  '{"Action":"output","Test":"TestB","Output":"    x_test.go:5: mismatch\\n"}\n'
                  '{"Action":"output","Test":"TestB","Output":"    --- PASS: detail\\n","OutputType":"error-continue"}\n'
                  '{"Action":"output","Test":"TestB","Output":"--- FAIL: TestB (0.50s)\\n"}\n'
                  '{"Action":"fail","Test":"TestB","Elapsed":0.5}\n'
                  '{"Action":"output","Test":"TestC","Output":"    later\\n"}\n'
                  '{"Action":"skip","Test":"TestC","Elapsed":0}\n'
                  '{"Action":"output","Output":"FAIL\\n"}\n'
                  '{"Action":"output","Output":"FAIL\\texample.com/m/cmd/engine\\t0.51s\\n"}\n'
                  '{"Action":"fail","Elapsed":0.51}\n')
        result = self.run_main(shards=1, select=1, STANDIN_FAIL="TestB", STANDIN_EVENTS=events)
        self.assertEqual(result.returncode, 1)
        self.assertEqual(result.stdout, "=== ./cmd/engine shard 1/1 (3 tests)\nlinker warning\n"
                         "WARNING: DATA RACE\n=== RUN   TestB\nplain stderr\n"
                         "    x_test.go:5: mismatch\n    --- PASS: detail\n--- FAIL: TestB (0.50s)\n"
                         "    later\nFAIL\nFAIL\texample.com/m/cmd/engine\t0.51s\n"
                         "--- ./cmd/engine shard 1/1 (3 tests): exit status 1\n")
        self.assertFalse((self.dir / "engine-1.json").exists())

    def test_incomplete_failure_output_survives_without_a_completion_event(self):
        events = ('{"Action":"output","Test":"TestB","Output":"=== RUN   TestB\\n"}\n'
                  '{"Action":"output","Test":"TestB","Output":"panic: test timed out\\n"}\n'
                  '{"Action":"output","Output":"FAIL\\texample.com/m/cmd/engine\\n"}\n'
                  '{"Action":"fail"}\n')
        result = self.run_main(select=2, STANDIN_FAIL="TestB", STANDIN_EVENTS=events)
        self.assertEqual(result.returncode, 1)
        self.assertIn("=== RUN   TestB\npanic: test timed out\nFAIL\texample.com/m/cmd/engine\n", result.stdout)

    def test_invalid_selection_fails_before_starting_go(self):
        for k in (0, -1, 3, "bad"):
            with self.subTest(shard=k):
                result = self.run_main(select=k)
                self.assertEqual(result.returncode, 1)
                self.assertIn("1..2", result.stderr)
                self.assertFalse(self.log.exists())

    def test_single_shard_requires_the_requested_number_of_groups(self):
        result = self.run_main(shards=4, select=1)
        self.assertEqual(result.returncode, 1)
        self.assertIn("expected 4 shards", result.stderr)
        self.assertFalse(self.profile.exists())

    def test_failed_selected_shard_writes_no_profile(self):
        result = self.run_main(select=2, STANDIN_FAIL="TestB")
        self.assertEqual(result.returncode, 1)
        self.assertIn("shard 2/2", result.stderr)
        self.assertFalse(self.profile.exists())

    def test_times_determine_the_shard_commands(self):
        path = self.dir / "times.json"
        path.write_text('{"TestA": 1, "TestB": 2, "TestC": 3.5}')
        result = self.run_main(times=path)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr, "")
        patterns = [args[args.index("-run") + 1] for args in self.invocations() if "-run" in args]
        self.assertCountEqual(patterns, ["^(TestC)$", "^(TestB|TestA)$"])

    def test_missing_times_warn_once_naming_every_unmeasured_test(self):
        path = self.dir / "times.json"
        path.write_text('{"TestB": 2, "TestRemoved": 100}')
        result = self.run_main(times=path)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(result.stderr.splitlines(),
                         ["go-test-shards: warning: missing timings for TestA, TestC"])

    def test_bad_times_fail_before_any_go_command(self):
        path = self.dir / "times.json"
        for data in (None, "{", "[]", '{"TestA": "1"}', '{"TestRemoved": -1}',
                     '{"TestA": true}', '{"TestA": NaN}', '{"TestA": Infinity}'):
            with self.subTest(data=data), mock.patch.object(run, "go") as go:
                if data is not None:
                    path.write_text(data)
                with self.assertRaisesRegex(run.ShardError, "times.json"):
                    run.main(self.command(times=path)[2:])
                go.assert_not_called()

    def test_a_passing_run_merges_every_profile(self):
        r = self.run_main()
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        self.assertEqual(self.profile.read_text(), "mode: atomic\nrest.go:1.1,2.2 1 1\nengine.go:1.1,2.2 1 2\n")

    def test_one_failing_invocation_fails_the_run_and_writes_no_profile(self):
        r = self.run_main(STANDIN_FAIL="TestB")
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("shard", r.stderr)
        self.assertFalse(self.profile.exists())

    def test_every_test_invocation_gets_the_flags_passed(self):
        r = self.run_main()
        self.assertEqual(r.returncode, 0, r.stdout + r.stderr)
        tests = [args for args in self.invocations() if args[0] == "test"]
        self.assertEqual(len(tests), 4)  # the listing, the other packages, two shards
        for args in tests:
            for flag in FLAGS:
                self.assertIn(flag, args)

    def test_the_other_packages_run_beside_the_shards_with_the_processors_left(self):
        self.run_main()
        rest = [args for args in self.invocations() if args[0] == "test" and "example.com/m/a" in args]
        self.assertEqual(len(rest), 1)
        self.assertEqual(rest[0][rest[0].index("-p") + 1], str(max(2, (os.cpu_count() or 1) - 2)))

    def test_a_shard_that_writes_no_profile_fails_the_run(self):
        r = self.run_main(STANDIN_NO_PROFILE="TestB")
        self.assertNotEqual(r.returncode, 0)
        self.assertFalse(self.profile.exists())

    def test_a_failing_go_list_shows_go_s_error_and_no_traceback(self):
        r = self.run_main(STANDIN_LIST_FAIL="1")
        self.assertEqual(r.returncode, 1)
        self.assertIn("go: cannot list: exploded", r.stdout + r.stderr)
        self.assertNotIn("Traceback", r.stderr)

    def test_an_interrupt_ends_every_go_test_it_started_and_fails_the_run(self):
        for number in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
            with self.subTest(signal=number.name):
                for f in self.dir.glob("*.started"):
                    f.unlink()
                for f in self.dir.glob("*.terminated"):
                    f.unlink()
                runner = subprocess.Popen(self.command(), cwd=self.dir, env=self.env(STANDIN_HANG="e"),
                                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
                try:
                    until = time.monotonic() + 30
                    # "e" is in "rest" and in both shards' patterns: three go tests hang.
                    while len(list(self.dir.glob("*.started"))) < 3 and time.monotonic() < until:
                        time.sleep(0.05)
                    self.assertEqual(len(list(self.dir.glob("*.started"))), 3)
                    runner.send_signal(number)  # the runner this test started, by its own handle
                    out, err = runner.communicate(timeout=30)
                finally:
                    if runner.poll() is None:
                        runner.kill()
                        runner.wait()
                self.assertNotEqual(runner.returncode, 0)
                started = sorted(f.stem for f in self.dir.glob("*.started"))
                ended = sorted(f.stem for f in self.dir.glob("*.terminated"))
                self.assertEqual(ended, started, out + err)
                self.assertFalse(self.profile.exists())


if __name__ == "__main__":
    unittest.main()
