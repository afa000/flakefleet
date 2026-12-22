// Package stats turns many runs of the same tests into failure rates.
package stats

import (
	"math"
	"sort"

	"github.com/afa000/flakefleet/internal/junit"
)

type Verdict string

const (
	Flaky       Verdict = "FLAKY"
	AlwaysFails Verdict = "ALWAYS FAILS"
	NoFailures  Verdict = "no failures seen" // deliberately not "stable"
	NotRun      Verdict = "always skipped"
)

// Test holds the counts for one test across all runs.
type Test struct {
	Name                    string
	Passed, Failed, Skipped int
}

// Runs is how many times the test actually executed.
func (t Test) Runs() int { return t.Passed + t.Failed }

// Rate is the observed share of executions that failed.
func (t Test) Rate() float64 {
	if t.Runs() == 0 {
		return 0
	}
	return float64(t.Failed) / float64(t.Runs())
}

func (t Test) Verdict() Verdict {
	switch {
	case t.Runs() == 0:
		return NotRun
	case t.Failed == 0:
		return NoFailures
	case t.Passed == 0:
		return AlwaysFails
	default:
		return Flaky
	}
}

// Tally adds up results run by run.
type Tally map[string]*Test

// Add records the results of one run. Call it exactly once per run: counting a
// run twice would change every failure rate.
func (t Tally) Add(cases []junit.Case) {
	for _, c := range cases {
		test := t[c.Name]
		if test == nil {
			test = &Test{Name: c.Name}
			t[c.Name] = test
		}
		switch c.Status {
		case junit.Passed:
			test.Passed++
		case junit.Failed:
			test.Failed++
		case junit.Skipped:
			test.Skipped++
		}
	}
}

// Tests returns every test, highest failure rate first.
func (t Tally) Tests() []Test {
	tests := make([]Test, 0, len(t))
	for _, test := range t {
		tests = append(tests, *test)
	}
	Sort(tests)
	return tests
}

// Sort puts the highest failure rate first.
func Sort(tests []Test) {
	sort.Slice(tests, func(i, j int) bool {
		if tests[i].Rate() != tests[j].Rate() {
			return tests[i].Rate() > tests[j].Rate()
		}
		return tests[i].Name < tests[j].Name
	})
}

// Wilson returns the 95% Wilson score interval for failures out of runs. Unlike
// the simpler normal approximation, it stays useful when failures are rare: zero
// failures still gives an upper bound above zero.
func Wilson(failures, runs int) (low, high float64) {
	if runs == 0 {
		return 0, 1
	}
	const z = 1.959964
	n := float64(runs)
	p := float64(failures) / n
	denominator := 1 + z*z/n
	center := (p + z*z/(2*n)) / denominator
	margin := z / denominator * math.Sqrt(p*(1-p)/n+z*z/(4*n*n))
	return max(0, center-margin), min(1, center+margin)
}
