package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/richard-whittemore/TrendInvesting/internal/report"
)

// A firing that stops before delivery because no channel can deliver or
// run.env cannot be read still corrects a channel start time ahead of the
// clock in an existing state file, and sends nothing (server.md, "After a
// clock step"). It never creates a state file, records no delivery and
// prunes nothing.

// exitCase is one of the early exits: set makes the firing take it, and the
// firing's error holds cause.
type exitCase struct {
	name, cause string
	set         func(t *testing.T, b *baselineRun)
}

// noChannel names ntfy without its secrets, so no channel reaches anyone.
func noChannel() exitCase {
	return exitCase{"no channel", "no delivery channel named", func(t *testing.T, b *baselineRun) {
		b.channels, b.getenv = "ntfy", env(map[string]string{})
	}}
}

// stdoutOnly names only the terminal, which reaches no one.
func stdoutOnly() exitCase {
	return exitCase{"stdout only", "no delivery channel named", func(t *testing.T, b *baselineRun) { b.channels = "stdout" }}
}

// unreadableRunEnv gives the firing a run.env that is there and cannot be
// read, in the shape named.
func unreadableRunEnv(shape string) exitCase {
	causes := map[string]string{"dangling link": "present but cannot be opened", "too large": "larger than", "directory": "not a regular file"}
	return exitCase{"run.env " + shape, causes[shape], func(t *testing.T, b *baselineRun) {
		t.Helper()
		dir := t.TempDir()
		path := filepath.Join(dir, "run.env")
		var err error
		switch shape {
		case "dangling link":
			err = os.Symlink(filepath.Join(dir, "nowhere"), path)
		case "too large":
			err = os.WriteFile(path, bytes.Repeat([]byte("A=1\n"), maxRunEnv/4+1), 0o600)
		case "directory":
			err = os.Mkdir(path, 0o700)
		}
		if err != nil {
			t.Fatal(err)
		}
		b.args = append(b.args, "-run-env", path, "-account", "joint")
	}}
}

// bothExits is one case of each early exit.
func bothExits() []exitCase { return []exitCase{noChannel(), unreadableRunEnv("dangling link")} }

var exitSample = t0.Add(time.Minute)

// fireEarly runs a firing that takes the exit, at exitSample, and checks it
// fails naming the exit's cause and sends nothing.
func (b *baselineRun) fireEarly(t *testing.T, exit exitCase) error {
	t.Helper()
	err := b.fire(func() time.Time { return exitSample }, b.relay)
	if err == nil || !strings.Contains(err.Error(), exit.cause) {
		t.Fatalf("want the early exit naming %q, got %v", exit.cause, err)
	}
	if len(b.sent) != 0 {
		t.Fatalf("an early exit sent %v", b.sent)
	}
	return err
}

// spySync records the name of every file flushed to disk; fail, when set,
// gives the flush of a name its result.
func spySync(t *testing.T, fail func(name string) error) *[]string {
	t.Helper()
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	var names []string
	syncFile = func(f *os.File) error {
		names = append(names, f.Name())
		if fail != nil {
			return fail(f.Name())
		}
		return nil
	}
	return &names
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// rawState is the state file decoded as written, refused counts included.
func rawState(t *testing.T, path string) delivered {
	t.Helper()
	var d delivered
	if err := json.Unmarshal(readBytes(t, path), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

func checkNoTemp(t *testing.T, state string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(state), ".reporter-state-*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func checkDeliveriesKept(t *testing.T, before, after delivered) {
	t.Helper()
	if !reflect.DeepEqual(before.Keys, after.Keys) || !reflect.DeepEqual(before.Sent, after.Sent) || !reflect.DeepEqual(before.Repeats, after.Repeats) {
		t.Errorf("an early exit changed the delivery records:\nbefore %+v\nafter  %+v", before, after)
	}
}

// futureState is a state file whose ntfy start time is ahead of the clock,
// with one delivery of another alert recorded.
func futureState() delivered {
	const other = "ntfy|other"
	return delivered{Keys: []string{other}, Sent: map[string]time.Time{other: t0}, Repeats: map[string]int{other: 2},
		Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)}}
}

func TestNoChannelStillCorrectsFutureBaseline(t *testing.T) {
	for _, exit := range []exitCase{noChannel(), stdoutOnly()} {
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), futureState())
			before := baselineState(t, b.state)
			exit.set(t, b)
			if err := b.fireEarly(t, exit); exit.name == "no channel" && !strings.Contains(err.Error(), "ntfy") {
				t.Errorf("the error does not name the channel: %v", err)
			}
			after := baselineState(t, b.state)
			checkCorrected(t, after, "ntfy")
			checkDeliveriesKept(t, before, after)
			b.channels, b.getenv = "ntfy,incidents", twoChannels()
			b.checkBacklog(t)
		})
	}
}

func TestUnreadableRunEnvStillCorrectsFutureBaseline(t *testing.T) {
	for _, shape := range []string{"dangling link", "too large", "directory"} {
		exit := unreadableRunEnv(shape)
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, withKillSwitch(t, haltedEntries(t)[:4]), futureState())
			before := baselineState(t, b.state)
			exit.set(t, b)
			_ = b.fireEarly(t, exit)
			after := baselineState(t, b.state)
			checkCorrected(t, after, "ntfy")
			checkDeliveriesKept(t, before, after)
		})
	}
}

func TestEarlyExitNeverCreatesState(t *testing.T) {
	for _, exit := range bothExits() {
		for _, missing := range []string{"no file", "no folder"} {
			t.Run(exit.name+"/"+missing, func(t *testing.T) {
				b := newBaselineRun(t, haltedEntries(t)[:4], delivered{})
				if missing == "no file" {
					if err := os.Remove(b.state); err != nil {
						t.Fatal(err)
					}
				} else {
					b.state = filepath.Join(filepath.Dir(b.state), "gone", "state.json")
				}
				exit.set(t, b)
				flushed := spySync(t, nil)
				_ = b.fireEarly(t, exit)
				if _, err := os.Lstat(b.state); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("an early exit created the state file: %v", err)
				}
				if len(*flushed) != 0 {
					t.Errorf("an early exit with no state file flushed %v", *flushed)
				}
			})
		}
	}
}

func TestEarlyExitWithNothingToConfirmLeavesStateByteIdentical(t *testing.T) {
	for _, exit := range bothExits() {
		for name, d := range map[string]delivered{
			"baseline behind": {Keys: []string{"ntfy|x"}, Baselines: map[string]time.Time{"ntfy": t0.Add(-time.Hour)}},
			"no baselines":    {Keys: []string{"ntfy|x"}, Sent: map[string]time.Time{"ntfy|x": t0}},
		} {
			t.Run(exit.name+"/"+name, func(t *testing.T) {
				b := newBaselineRun(t, haltedEntries(t)[:4], d)
				raw := readBytes(t, b.state)
				exit.set(t, b)
				flushed := spySync(t, nil)
				_ = b.fireEarly(t, exit)
				if !bytes.Equal(raw, readBytes(t, b.state)) || len(*flushed) != 0 {
					t.Errorf("state touched: flushed %v\nbefore %s\nafter  %s", *flushed, raw, readBytes(t, b.state))
				}
			})
		}
	}
}

// zeroState holds a present zero for ntfy and nothing ahead of the clock.
func zeroState() delivered {
	return delivered{Keys: []string{"ntfy|x"}, Baselines: map[string]time.Time{"ntfy": {}, "incidents": t0}}
}

func TestEarlyExitFlushesLoadedZeroDirectory(t *testing.T) {
	for _, exit := range bothExits() {
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], zeroState())
			raw := readBytes(t, b.state)
			exit.set(t, b)
			flushed := spySync(t, nil)
			_ = b.fireEarly(t, exit)
			if !slices.Equal(*flushed, []string{filepath.Dir(b.state)}) {
				t.Errorf("want one flush of the state folder, got %v", *flushed)
			}
			if !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the state file was rewritten: %s", readBytes(t, b.state))
			}
			checkNoTemp(t, b.state)
		})
	}
}

func TestEarlyExitZeroFlushFailureNamed(t *testing.T) {
	for _, exit := range bothExits() {
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], zeroState())
			raw := readBytes(t, b.state)
			exit.set(t, b)
			failure := errors.New("folder flush failed")
			spySync(t, func(string) error { return failure })
			err := b.fireEarly(t, exit)
			if !errors.Is(err, failure) || !strings.Contains(err.Error(), "write state") {
				t.Errorf("want the flush error named with the exit's, got %v", err)
			}
			if !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the state file was rewritten: %s", readBytes(t, b.state))
			}
		})
	}
}

func TestEarlyExitUnreadableStateKeptAndNamed(t *testing.T) {
	for _, exit := range bothExits() {
		for _, shape := range []string{"undecodable", "empty", "mode 000"} {
			t.Run(exit.name+"/"+shape, func(t *testing.T) {
				if shape == "mode 000" && os.Geteuid() == 0 {
					t.Skip("root reads a file of mode 000")
				}
				b := newBaselineRun(t, haltedEntries(t)[:4], delivered{})
				raw := map[string][]byte{"undecodable": []byte("{"), "empty": {}, "mode 000": readBytes(t, b.state)}[shape]
				if err := os.WriteFile(b.state, raw, 0o600); err != nil {
					t.Fatal(err)
				}
				if shape == "mode 000" {
					if err := os.Chmod(b.state, 0); err != nil {
						t.Fatal(err)
					}
				}
				exit.set(t, b)
				flushed := spySync(t, nil)
				err := b.fireEarly(t, exit)
				if !strings.Contains(err.Error(), "state file is unreadable") && !strings.Contains(err.Error(), "read state") {
					t.Errorf("the error does not name the state file: %v", err)
				}
				if err := os.Chmod(b.state, 0o600); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(raw, readBytes(t, b.state)) || len(*flushed) != 0 {
					t.Errorf("state touched: flushed %v, bytes %q", *flushed, readBytes(t, b.state))
				}
			})
		}
	}
}

func TestEarlyExitCorrectionSaveFailureNamed(t *testing.T) {
	failure := errors.New("flush failed")
	for _, exit := range bothExits() {
		t.Run(exit.name+"/folder not writable", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root writes into a folder of mode 0500")
			}
			b := newBaselineRun(t, haltedEntries(t)[:4], futureState())
			raw := readBytes(t, b.state)
			exit.set(t, b)
			dir := filepath.Dir(b.state)
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			if err := b.fireEarly(t, exit); !strings.Contains(err.Error(), "write state") {
				t.Errorf("the save error is not named: %v", err)
			}
			if !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the old state was not kept: %s", readBytes(t, b.state))
			}
			checkNoTemp(t, b.state)
		})
		t.Run(exit.name+"/file flush", func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], futureState())
			raw := readBytes(t, b.state)
			exit.set(t, b)
			spySync(t, func(name string) error {
				if name == filepath.Dir(b.state) {
					return nil
				}
				return failure
			})
			if err := b.fireEarly(t, exit); !errors.Is(err, failure) {
				t.Errorf("the save error is not named: %v", err)
			}
			if !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the old state was not kept: %s", readBytes(t, b.state))
			}
			checkNoTemp(t, b.state)
		})
		t.Run(exit.name+"/zero and future, save fails", func(t *testing.T) {
			d := futureState()
			d.Baselines["incidents"] = time.Time{}
			b := newBaselineRun(t, haltedEntries(t)[:4], d)
			raw := readBytes(t, b.state)
			exit.set(t, b)
			dir := filepath.Dir(b.state)
			flushed := spySync(t, func(name string) error {
				if name == dir {
					return nil
				}
				return failure
			})
			if err := b.fireEarly(t, exit); !errors.Is(err, failure) {
				t.Errorf("the save error is not named: %v", err)
			}
			if !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the old state was not kept: %s", readBytes(t, b.state))
			}
			checkNoTemp(t, b.state)
			if n := len(*flushed); n < 2 || (*flushed)[n-1] != dir || (*flushed)[n-2] == dir {
				t.Errorf("want the folder flushed after the failed save, got %v", *flushed)
			}
		})
		t.Run(exit.name+"/directory flush", func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], futureState())
			exit.set(t, b)
			dir := filepath.Dir(b.state)
			spySync(t, func(name string) error {
				if name == dir {
					return failure
				}
				return nil
			})
			if err := b.fireEarly(t, exit); !errors.Is(err, failure) || !strings.Contains(err.Error(), "write state") {
				t.Errorf("the folder flush error is not named: %v", err)
			}
			checkCorrected(t, baselineState(t, b.state), "ntfy")
			raw := readBytes(t, b.state)
			flushed := spySync(t, nil)
			_ = b.fireEarly(t, exit)
			if !slices.Equal(*flushed, []string{dir}) || !bytes.Equal(raw, readBytes(t, b.state)) {
				t.Errorf("the next early exit must flush the folder again and only that: %v", *flushed)
			}
		})
	}
}

// The early exit prunes nothing and ends no set-aside: the state holds a
// receipt past its emergency's life and margin, which the main path prunes
// (pruneReceipts), and a records set-aside page with no refused tracker count
// loaded, which the main path ends (alerts-and-dashboard.md, "repeat counts in
// the state file are refused"). Both, and the refused count, survive as
// written.
func TestEarlyExitCorrectionKeepsRefusedCountsAndKeys(t *testing.T) {
	aside := "ntfy|" + report.ChannelRecordsRefusedAlert("joint", issuesChannel, errCountOutOfRange, time.Time{}).Key
	expired := exitSample.Add(-pushoverExpire - receiptMargin - time.Minute)
	receipt := channelKey(receiptChannel("pushover", "r1", expired), "halt")
	for _, exit := range bothExits() {
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], delivered{
				Keys:      []string{"ntfy|x", aside, receipt},
				Sent:      map[string]time.Time{"ntfy|x": t0, aside: t0},
				Repeats:   map[string]int{"ntfy|x": 1, "ntfy|refused": -1},
				Baselines: map[string]time.Time{"ntfy": t0.Add(time.Hour)},
			})
			before := rawState(t, b.state)
			exit.set(t, b)
			_ = b.fireEarly(t, exit)
			after := rawState(t, b.state)
			checkCorrected(t, after, "ntfy")
			checkDeliveriesKept(t, before, after)
		})
	}
}

func TestEarlyExitCorrectsAgainstOneReading(t *testing.T) {
	for _, exit := range bothExits() {
		t.Run(exit.name, func(t *testing.T) {
			b := newBaselineRun(t, haltedEntries(t)[:4], delivered{
				Baselines: map[string]time.Time{"ntfy": exitSample.Add(time.Nanosecond), "incidents": exitSample}})
			exit.set(t, b)
			// Any later reading is an hour earlier: only the first counts.
			at := exitSample
			err := b.fire(func() time.Time {
				now := at
				at = exitSample.Add(-time.Hour)
				return now
			}, b.relay)
			if err == nil || !strings.Contains(err.Error(), exit.cause) {
				t.Fatalf("want the early exit, got %v", err)
			}
			d := baselineState(t, b.state)
			checkCorrected(t, d, "ntfy")
			if !d.Baselines["incidents"].Equal(exitSample) {
				t.Errorf("a baseline equal to the reading was changed: %v", d.Baselines)
			}
		})
	}
}
