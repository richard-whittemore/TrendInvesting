"""Tests of run.py: the sharded Go package's tests are split so every test go
test -list reports runs in exactly one shard, and the shards' coverage
profiles merge into one whose counters are summed (docs/development.md,
"Sharded Go tests")."""
import importlib.util
from pathlib import Path
import tempfile
import unittest

RUN = Path(__file__).resolve().parent / "run.py"
spec = importlib.util.spec_from_file_location("go_test_shards_run", RUN)
run = importlib.util.module_from_spec(spec)
spec.loader.exec_module(run)


class ListTest(unittest.TestCase):
    def test_reads_tests_examples_and_fuzz_targets_but_not_benchmarks(self):
        out = "TestB\nTestA\nExampleX\nFuzzY\nBenchmarkZ\nok  \texample.com/p\t0.01s\n"
        self.assertEqual(run.parse_list(out), ["ExampleX", "FuzzY", "TestA", "TestB"])

    def test_an_empty_listing_is_refused(self):
        with self.assertRaises(run.ShardError):
            run.parse_list("ok  \texample.com/p\t0.01s\n")


class PartitionTest(unittest.TestCase):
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


if __name__ == "__main__":
    unittest.main()
