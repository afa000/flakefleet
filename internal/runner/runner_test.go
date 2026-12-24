package runner

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/afa000/flakefleet/internal/junit"
)

const (
	passing = `<testsuite><testcase name="a"/></testsuite>`
	failing = `<testsuite><testcase name="a"><failure/></testcase></testsuite>`
)

// fakeDocker answers like Docker would for one container.
type fakeDocker struct {
	createErr error
	hang      bool
	state     string
	report    string // empty means the suite wrote no report
	files     []file // used instead of report if the suite wrote a folder
	removed   bool
}

// file is one entry of a report folder. A name ending in / is a folder.
type file struct {
	name, content string
	age           time.Duration // how long before the run started it was written
}

var containerStart = time.Now()

func (f *fakeDocker) run(ctx context.Context, args ...string) ([]byte, error) {
	switch args[0] {
	case "create":
		return []byte("container1\n"), f.createErr
	case "start":
		if f.hang {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, nil
	case "inspect":
		return []byte(f.state + " " + containerStart.UTC().Format(time.RFC3339Nano) + "\n"), nil
	case "cp":
		files := f.files
		if f.report != "" {
			files = []file{{name: "report.txt", content: f.report}}
		}
		if files == nil {
			return nil, errors.New("no such file")
		}
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		for _, file := range files {
			header := tar.Header{Name: file.name, Size: int64(len(file.content)), ModTime: containerStart.Add(-file.age)}
			if strings.HasSuffix(file.name, "/") {
				header.Typeflag = tar.TypeDir
			}
			w.WriteHeader(&header)
			w.Write([]byte(file.content))
		}
		w.Close()
		return buf.Bytes(), nil
	case "rm":
		f.removed = ctx.Err() == nil
		return nil, nil
	}
	return nil, errors.New("unexpected docker command: " + args[0])
}

func TestRunDecidesWhatEachOutcomeMeans(t *testing.T) {
	for _, c := range []struct {
		name   string
		docker fakeDocker
		want   Outcome
	}{
		{"all tests pass", fakeDocker{state: "exited false 0", report: passing}, Completed},
		{"a failing test is a result", fakeDocker{state: "exited false 1", report: failing}, Completed},
		{"container cannot be created", fakeDocker{createErr: errors.New("daemon is down")}, SystemError},
		{"container never starts", fakeDocker{state: "created false 127"}, SystemError},
		{"out of memory", fakeDocker{state: "exited true 137", report: failing}, NoResult},
		{"no report", fakeDocker{state: "exited false 2"}, NoResult},
		{"damaged report", fakeDocker{state: "exited false 0", report: "<testsuite>"}, NoResult},
		{"exit code disagrees with report", fakeDocker{state: "exited false 3", report: passing}, NoResult},
		{"suite hangs", fakeDocker{hang: true}, TimedOut},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := Run(t.Context(), c.docker.run, Config{Timeout: 20 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != c.want {
				t.Errorf("got %q (%s), want %q", got.Outcome, got.Detail, c.want)
			}
			if (got.Outcome == Completed) != (len(got.Cases) > 0) {
				t.Errorf("outcome %q came with %d test results", got.Outcome, len(got.Cases))
			}
			if c.docker.createErr == nil && !c.docker.removed {
				t.Error("container was not removed")
			}
		})
	}
}

func TestRunCancelledByUserIsNotATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	docker := fakeDocker{hang: true}
	_, err := Run(ctx, docker.run, Config{Timeout: time.Minute})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got error %v, want context.Canceled", err)
	}
	if !docker.removed {
		t.Error("container was not removed after cancellation")
	}
}

func TestOnlyExpiredContainersAreRemoved(t *testing.T) {
	now := time.Now().Unix()
	list := fmt.Sprintf("old1 %d\nbusy %d\nstuck %d\nodd ?\nold2 %d\n", now-5, now+60, now-5, now-900)
	var removed []string
	docker := func(_ context.Context, args ...string) ([]byte, error) {
		id := args[len(args)-1]
		switch {
		case args[0] == "ps":
			return []byte(list), nil
		case id == "stuck":
			return nil, errors.New("removal is already in progress")
		}
		removed = append(removed, id)
		return nil, nil
	}
	n, err := RemoveExpired(t.Context(), docker)
	if n != 2 || !slices.Equal(removed, []string{"old1", "old2"}) {
		t.Errorf("removed %d: %v; want old1 and old2, and never the busy one", n, removed)
	}
	if err == nil {
		t.Error("the containers that could not be handled were not reported")
	}
}

func TestContainersExpireAfterTheTimeLimit(t *testing.T) {
	const limit = time.Hour
	fake := fakeDocker{state: "exited false 0", report: passing}
	var expires int64
	docker := func(ctx context.Context, args ...string) ([]byte, error) {
		for _, arg := range args {
			if value, ok := strings.CutPrefix(arg, expiresLabel+"="); ok {
				fmt.Sscan(value, &expires)
			}
		}
		return fake.run(ctx, args...)
	}
	if _, err := Run(t.Context(), docker, Config{Timeout: limit}); err != nil {
		t.Fatal(err)
	}
	if left := time.Until(time.Unix(expires, 0)); left <= limit {
		t.Errorf("container expires in %s, before its run has to end", left)
	}
}

func TestReportFolder(t *testing.T) {
	const other = `<testsuite><testcase name="b"/></testsuite>`
	folder := file{name: "test/"}
	for _, c := range []struct {
		name    string
		exit    int
		files   []file
		outcome Outcome
		want    []junit.Case
	}{
		{"one report per class", 1, []file{folder, {name: "test/TEST-A.xml", content: failing}, {name: "test/TEST-B.xml", content: other}},
			Completed, []junit.Case{{Name: "a", Status: junit.Failed}, {Name: "b", Status: junit.Passed}}},
		{"a failure is kept if two reports list the same test", 1, []file{folder, {name: "test/1.xml", content: failing}, {name: "test/2.xml", content: passing}},
			Completed, []junit.Case{{Name: "a", Status: junit.Failed}}},
		{"other files and empty suites are ignored", 0, []file{folder, {name: "test/binary/"}, {name: "test/binary/results.bin", content: "?"},
			{name: "test/none.xml", content: "<testsuite/>"}, {name: "test/B.xml", content: other}},
			Completed, []junit.Case{{Name: "b", Status: junit.Passed}}},
		{"one damaged report spoils the run", 0, []file{folder, {name: "test/A.xml", content: "<testsuite>"}, {name: "test/B.xml", content: other}}, NoResult, nil},
		{"one old report spoils the run", 0, []file{folder, {name: "test/A.xml", content: passing}, {name: "test/B.xml", content: other, age: time.Hour}}, NoResult, nil},
		{"a single old report", 0, []file{{name: "report.xml", content: passing, age: time.Hour}}, NoResult, nil},
		{"empty folder", 0, []file{folder}, NoResult, nil},
		{"only empty suites", 0, []file{folder, {name: "test/A.xml", content: "<testsuite/>"}}, NoResult, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			docker := fakeDocker{state: fmt.Sprintf("exited false %d", c.exit), files: c.files}
			got, err := Run(t.Context(), docker.run, Config{Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if got.Outcome != c.outcome || !slices.Equal(got.Cases, c.want) {
				t.Errorf("got %q %v (%s), want %q %v", got.Outcome, got.Cases, got.Detail, c.outcome, c.want)
			}
		})
	}
}
