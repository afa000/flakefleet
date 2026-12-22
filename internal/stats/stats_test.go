package stats

import (
	"math"
	"testing"

	"github.com/afa000/flakefleet/internal/junit"
)

func TestTallyCountsAndSorts(t *testing.T) {
	tally := Tally{}
	tally.Add([]junit.Case{{Name: "a", Status: junit.Passed}, {Name: "b", Status: junit.Failed}, {Name: "c", Status: junit.Skipped}})
	tally.Add([]junit.Case{{Name: "a", Status: junit.Passed}, {Name: "b", Status: junit.Passed}, {Name: "d", Status: junit.Failed}})

	want := []struct {
		name    string
		rate    float64
		verdict Verdict
	}{
		{"d", 1, AlwaysFails}, {"b", 0.5, Flaky}, {"a", 0, NoFailures}, {"c", 0, NotRun},
	}
	got := tally.Tests()
	if len(got) != len(want) {
		t.Fatalf("got %d tests, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Name != w.name || got[i].Rate() != w.rate || got[i].Verdict() != w.verdict {
			t.Errorf("position %d: got %s %v %q, want %+v", i, got[i].Name, got[i].Rate(), got[i].Verdict(), w)
		}
	}
}

func TestWilson(t *testing.T) {
	for _, c := range []struct {
		failures, runs int
		low, high      float64
	}{
		{0, 0, 0, 1},
		{0, 100, 0, 0.0370},
		{5, 100, 0.0215, 0.1118},
		{50, 100, 0.4038, 0.5962},
		{100, 100, 0.9630, 1},
	} {
		low, high := Wilson(c.failures, c.runs)
		if math.Abs(low-c.low) > 0.0001 || math.Abs(high-c.high) > 0.0001 {
			t.Errorf("Wilson(%d, %d) = %.4f, %.4f, want %.4f, %.4f", c.failures, c.runs, low, high, c.low, c.high)
		}
	}
}
