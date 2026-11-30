package eval

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestWilson(t *testing.T) {
	// Reference values: 0/20 -> 0 to 0.161, 20/20 -> 0.839 to 1, 10/20 -> 0.299 to 0.701.
	for _, c := range []struct {
		k, n   int
		lo, hi float64
	}{{0, 20, 0, 0.1611}, {20, 20, 0.8389, 1}, {10, 20, 0.2993, 0.7007}} {
		lo, hi := Wilson(c.k, c.n)
		if math.Abs(lo-c.lo) > 0.001 || math.Abs(hi-c.hi) > 0.001 {
			t.Errorf("%d/%d: %f %f", c.k, c.n, lo, hi)
		}
	}
	if lo, hi := Wilson(0, 0); lo != 0 || hi != 1 {
		t.Error("no data must give the full interval")
	}
}

func TestMedianAndSpread(t *testing.T) {
	if median([]float64{3, 1, 2}) != 2 || median([]float64{4, 1, 2, 3}) != 2.5 || !math.IsNaN(median(nil)) {
		t.Error("median")
	}
	if spread(nil) != "-" || spread([]float64{1, 3, 2}) != "2 (1 to 3)" {
		t.Error(spread([]float64{1, 3, 2}))
	}
}

func TestTablesSeparateSetsAndNeverInvent(t *testing.T) {
	if out := Tables(nil); strings.Count(out, "Not measured yet") < 4 {
		t.Fatal(out)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.Encode(Record{Kind: "search", Set: "dev", App: "a", Variant: "buggy", Strategy: "random", Budget: "runs", Seed: 1, Found: true, FirstRun: 7, FirstMS: 70, Replayed: 5, ReplayTried: 5})
	enc.Encode(Record{Kind: "search", Set: "dev", App: "a", Variant: "buggy", Strategy: "random", Budget: "runs", Seed: 2})
	enc.Encode(Record{Kind: "search", Set: "dev", App: "a", Variant: "fixed", Strategy: "random", Budget: "runs", Seed: 1, Found: true})
	enc.Encode(Record{Kind: "search", Set: "dev", App: "a", Variant: "buggy", Strategy: "stress", Budget: "runs", Seed: 1, Problem: "error: boom"})
	recs, err := Read(&buf)
	if err != nil || len(recs) != 4 {
		t.Fatal(err)
	}
	out := Tables(recs)
	for _, want := range []string{"1/2 (50%", "1/1 (100%", "5 of 5", "median run 7", "error: boom", "0/0 (0%, CI 0 to 100), 1 errored", "## Held-out apps (never run before the evaluation)\n\nNot measured yet."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if _, err := Read(strings.NewReader("{bad\n")); err == nil {
		t.Error("bad record accepted")
	}
}
