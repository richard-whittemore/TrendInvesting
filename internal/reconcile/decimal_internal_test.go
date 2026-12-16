package reconcile

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// TestDecimalIsTheSameFigureInEitherNotation reads every number in the
// committed synthetic logs: its shortest decimal is one exact figure, in
// plain ('f') or exponent ('g') notation, so the cents a reconciliation
// compares do not depend on the notation (ADR 0019, "Quantities and
// unexplained cash residuals both have zero tolerance").
func TestDecimalIsTheSameFigureInEitherNotation(t *testing.T) {
	logs, err := filepath.Glob("../../cmd/engine/testdata/shadow-replay/*.log")
	if err != nil || len(logs) == 0 {
		t.Fatalf("no committed logs: %v", err)
	}
	seen := map[float64]bool{}
	named := map[string]int{}
	var walk func(key string, v any)
	walk = func(key string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				walk(k, child)
			}
		case []any:
			for _, child := range v {
				walk(key, child)
			}
		case float64:
			seen[v] = true
			named[key]++
		}
	}
	for _, name := range logs {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewScanner(f)
		lines.Buffer(nil, 64<<20)
		for lines.Scan() {
			var record any
			if err := json.Unmarshal(lines.Bytes(), &record); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			walk("", record)
		}
		if err := errors.Join(lines.Err(), f.Close()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for _, key := range []string{"price", "total_cash"} {
		if named[key] == 0 {
			t.Errorf("the logs hold no %q, so they say nothing about it", key)
		}
	}
	// 'g' writes an exponent below 1e-4 and from 1e21, so figures around both
	// bounds are read too, whatever the logs hold.
	for _, v := range []float64{1e-4, 1e-5, 0.145, 1e20, 1e21, 1234567890123456789012, math.MaxFloat64, math.SmallestNonzeroFloat64} {
		seen[v] = true
	}
	for v := range seen {
		for _, x := range []float64{v, -v} {
			plain, ok := new(big.Rat).SetString(strconv.FormatFloat(x, 'f', -1, 64))
			if !ok {
				t.Fatalf("%v has no plain decimal", x)
			}
			if got := decimal(x); got.Cmp(plain) != 0 {
				t.Errorf("decimal(%v) = %v, want the plain notation's %v", x, got, plain)
			}
		}
	}
}

// TestAFigureThatIsNotFiniteStopsTheReconciliation: the payloads refuse one
// before it gets here, so one that does is a fault, never a counted amount.
func TestAFigureThatIsNotFiniteStopsTheReconciliation(t *testing.T) {
	for _, x := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		t.Run(fmt.Sprint(x), func(t *testing.T) {
			want := fmt.Sprintf("reconcile: %v has no decimal figure", x)
			defer func() {
				if got := recover(); got != want {
					t.Errorf("Cents(%v) panicked with %v, want %q", x, got, want)
				}
			}()
			cents, err := Cents(x)
			t.Errorf("Cents(%v) = %d, %v", x, cents, err)
		})
	}
}
