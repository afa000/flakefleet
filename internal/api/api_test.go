package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/afa000/flakefleet/internal/api"
	"github.com/afa000/flakefleet/internal/junit"
	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/store"
	"github.com/afa000/flakefleet/internal/testenv"
)

func TestCampaignsAPI(t *testing.T) {
	db, _ := testenv.Store(t)
	docker := func(_ context.Context, args ...string) ([]byte, error) {
		if args[len(args)-1] == "missing" {
			return nil, errors.New("no such image")
		}
		return []byte("sha256:abc\n"), nil
	}
	h := api.Handler(db, docker)
	call := func(method, path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	for _, c := range []struct {
		name, kind, body string
		code             int
	}{
		{"a web page's plain-text request", "text/plain", `{"image":"x"}`, http.StatusUnsupportedMediaType},
		{"no image", "application/json", `{}`, http.StatusBadRequest},
		{"zero runs", "application/json", `{"image":"x","runs":0}`, http.StatusBadRequest},
		{"too many runs", "application/json", `{"image":"x","runs":10001}`, http.StatusBadRequest},
		{"no time limit", "application/json", `{"image":"x","timeout_seconds":0}`, http.StatusBadRequest},
		{"misspelled field", "application/json", `{"image":"x","run":5}`, http.StatusBadRequest},
		{"unknown image", "application/json", `{"image":"missing"}`, http.StatusBadRequest},
	} {
		if w := call("POST", "/campaigns", c.kind, c.body); w.Code != c.code {
			t.Errorf("%s: got %d %s, want %d", c.name, w.Code, w.Body, c.code)
		}
	}

	w := call("POST", "/campaigns", "application/json", `{"image":"x","runs":2}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var created struct{ ID int64 }
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveResult(t.Context(), store.Job{Campaign: created.ID, Run: 1}, "w", runner.Result{
		Outcome: runner.Completed, Cases: []junit.Case{{Name: "a", Status: junit.Failed}},
	}); err != nil {
		t.Fatal(err)
	}

	w = call("GET", w.Header().Get("Location"), "", "")
	for _, want := range []string{`"image":"sha256:abc"`, `"pending":1`, `"completed":1`, `"name":"a"`, `"failed":1`} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("response is missing %s: %s", want, w.Body)
		}
	}

	if _, err := db.SaveFailure(t.Context(), store.Job{Campaign: created.ID, Run: 2}, "w", "no such image", 0, true); err != nil {
		t.Fatal(err)
	}
	campaign := fmt.Sprintf("/campaigns/%d", created.ID)
	for _, c := range []struct{ method, path, kind, want string }{
		{"GET", "/dead-letters", "", `[{"run":2,"attempts":1,"worker":"w","detail":"no such image"}]`},
		{"POST", "/replay", "text/plain", `{"error":"Content-Type must be application/json"}`},
		{"POST", "/replay", "application/json", `{"replayed":1}`},
		{"POST", "/replay", "application/json", `{"replayed":0}`},
		{"GET", "/dead-letters", "", `[]`},
	} {
		if w := call(c.method, campaign+c.path, c.kind, ""); strings.TrimSpace(w.Body.String()) != c.want {
			t.Errorf("%s %s: got %d %s, want %s", c.method, c.path, w.Code, w.Body, c.want)
		}
	}
	if w := call("POST", "/campaigns/999/replay", "application/json", ""); w.Code != http.StatusNotFound {
		t.Errorf("replay of an unknown campaign: got %d, want 404", w.Code)
	}

	for _, path := range []string{"/campaigns/999", "/campaigns/abc", "/campaigns/999/dead-letters"} {
		if w := call("GET", path, "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, w.Code)
		}
	}
}
