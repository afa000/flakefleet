package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// dockerWithReports returns a fake Docker whose nth container writes the nth
// report. An empty report means the run left none.
func dockerWithReports(reports ...string) func(context.Context, ...string) ([]byte, error) {
	n := -1
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch args[0] {
		case "create":
			n++
		case "inspect":
			return []byte("exited false 0 2026-01-01T00:00:00Z"), nil
		case "cp":
			if reports[n] == "" {
				return nil, errors.New("no such file")
			}
			var buf bytes.Buffer
			w := tar.NewWriter(&buf)
			w.WriteHeader(&tar.Header{Name: "report.xml", Typeflag: tar.TypeReg, Size: int64(len(reports[n])), ModTime: time.Now()})
			w.Write([]byte(reports[n]))
			w.Close()
			return buf.Bytes(), nil
		}
		return []byte("id"), nil
	}
}

func TestExitCodesAndCounts(t *testing.T) {
	const (
		pass = `<testsuite><testcase name="a"/></testsuite>`
		fail = `<testsuite><testcase name="a"><failure/></testcase></testsuite>`
	)
	for _, c := range []struct {
		name    string
		runs    string
		reports []string
		code    int
		output  string
	}{
		{"all pass", "2", []string{pass, pass}, exitClean, "0/2"},
		{"one failure", "3", []string{pass, fail, pass}, exitFailures, "1/3"},
		{"a run without a report is not counted", "3", []string{pass, "", fail}, exitError, "1/2"},
		{"gives up when nothing works", "9", []string{"", "", ""}, exitError, "3 without a result"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			code := runLocal(t.Context(), dockerWithReports(c.reports...), []string{"-image", "x", "-runs", c.runs}, &out, io.Discard)
			if code != c.code {
				t.Errorf("exit code %d, want %d", code, c.code)
			}
			if !strings.Contains(out.String(), c.output) {
				t.Errorf("output does not contain %q:\n%s", c.output, out.String())
			}
		})
	}
}

func TestRejectsBadUsage(t *testing.T) {
	for _, args := range [][]string{{}, {"-image", "x", "-runs", "0"}, {"-nope"}} {
		if code := runLocal(t.Context(), dockerWithReports(), args, io.Discard, io.Discard); code != exitError {
			t.Errorf("%v: exit code %d, want %d", args, code, exitError)
		}
	}
}
