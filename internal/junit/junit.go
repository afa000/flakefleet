// Package junit reads the JUnit XML reports that most test tools can produce.
package junit

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
)

type Status string

const (
	Passed  Status = "passed"
	Failed  Status = "failed"
	Skipped Status = "skipped"
)

// Case is the result of one test in one run.
type Case struct {
	Name   string
	Status Status
}

// suite matches both <testsuites> and <testsuite>, which can be nested.
type suite struct {
	XMLName xml.Name
	Suites  []suite    `xml:"testsuite"`
	Cases   []testCase `xml:"testcase"`
}

type testCase struct {
	Class   string    `xml:"classname,attr"`
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
	Skipped *struct{} `xml:"skipped"`
}

// ErrNoTests means that a report is fine but lists no tests.
var ErrNoTests = errors.New("JUnit report contains no tests")

// Parse returns one Case per distinct test name in a report.
func Parse(r io.Reader) ([]Case, error) {
	var root suite
	if err := xml.NewDecoder(r).Decode(&root); err != nil {
		return nil, fmt.Errorf("read JUnit report: %w", err)
	}
	if n := root.XMLName.Local; n != "testsuites" && n != "testsuite" {
		return nil, fmt.Errorf("not a JUnit report: root element is <%s>", n)
	}

	var cases []Case
	var walk func(suite)
	walk = func(s suite) {
		for _, tc := range s.Cases {
			cases = append(cases, Case{Name: tc.fullName(), Status: tc.status()})
		}
		for _, child := range s.Suites {
			walk(child)
		}
	}
	walk(root)

	if len(cases) == 0 {
		return nil, ErrNoTests
	}
	return Merge(cases), nil
}

// Merge returns one Case per distinct test name. If a name is listed more than
// once, a failure wins over a pass, and a pass wins over a skip.
func Merge(cases []Case) []Case {
	var merged []Case
	index := map[string]int{}
	for _, c := range cases {
		i, seen := index[c.Name]
		if !seen {
			index[c.Name] = len(merged)
			merged = append(merged, c)
		} else if rank(c.Status) > rank(merged[i].Status) {
			merged[i].Status = c.Status
		}
	}
	return merged
}

func (tc testCase) fullName() string {
	if tc.Class == "" {
		return tc.Name
	}
	return tc.Class + "." + tc.Name
}

func (tc testCase) status() Status {
	switch {
	case tc.Failure != nil || tc.Error != nil:
		return Failed
	case tc.Skipped != nil:
		return Skipped
	default:
		return Passed
	}
}

func rank(s Status) int {
	switch s {
	case Failed:
		return 2
	case Passed:
		return 1
	default:
		return 0
	}
}
