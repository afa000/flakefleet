package junit

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	report := `<testsuites><testsuite>
		<testcase classname="pkg.A" name="ok"/>
		<testcase classname="pkg.A" name="bad"><failure message="no">trace</failure></testcase>
		<testsuite>
			<testcase name="crashed"><error/></testcase>
			<testcase name="later"><skipped/></testcase>
		</testsuite>
	</testsuite></testsuites>`
	want := []Case{
		{"pkg.A.ok", Passed}, {"pkg.A.bad", Failed}, {"crashed", Failed}, {"later", Skipped},
	}
	got, err := Parse(strings.NewReader(report))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseSingleSuiteKeepsTheFailureOfARepeatedName(t *testing.T) {
	report := `<testsuite>
		<testcase name="a"><failure/></testcase>
		<testcase name="a"/>
	</testsuite>`
	got, err := Parse(strings.NewReader(report))
	if err != nil {
		t.Fatal(err)
	}
	if want := []Case{{"a", Failed}}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseRejectsUnusableReports(t *testing.T) {
	for name, report := range map[string]string{
		"empty":     "",
		"cut off":   `<testsuite><testcase name="a"/>`,
		"not junit": `<html></html>`,
		"no tests":  `<testsuite></testsuite>`,
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := Parse(strings.NewReader(report)); err == nil {
				t.Errorf("expected an error, got %v", got)
			}
		})
	}
}
