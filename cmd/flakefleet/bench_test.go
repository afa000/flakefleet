package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestBenchComparesMedians(t *testing.T) {
	var out bytes.Buffer
	printBench(&out, []int{1, 4}, map[int][]time.Duration{
		1: {90 * time.Second, 40 * time.Second, 30 * time.Second}, // one slow round
		4: {19 * time.Second, 21 * time.Second},
	})
	rows := strings.Split(out.String(), "\n")
	if got, want := strings.Fields(rows[1]), []string{"1", "40.0s", "30.0s", "90.0s", "1.00x", "100%"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, want := strings.Fields(rows[2]), []string{"4", "20.0s", "19.0s", "21.0s", "2.00x", "50%"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestParseCounts(t *testing.T) {
	if got, err := parseCounts("4, 1,2,1"); err != nil || !slices.Equal(got, []int{1, 2, 4}) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, bad := range []string{"", "0", "1,x"} {
		if _, err := parseCounts(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
