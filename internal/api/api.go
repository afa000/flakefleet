// Package api accepts campaigns and reports their progress over HTTP.
package api

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/afa000/flakefleet/internal/runner"
	"github.com/afa000/flakefleet/internal/stats"
	"github.com/afa000/flakefleet/internal/store"
)

const (
	maxRuns    = 10_000
	maxTimeout = 24 * 60 * 60 // seconds
)

type campaignRequest struct {
	Image          string   `json:"image"`
	Command        []string `json:"command"`
	Report         string   `json:"report"`
	TimeoutSeconds int      `json:"timeout_seconds"`
	Runs           int      `json:"runs"`
}

type campaignResponse struct {
	ID           int64        `json:"id"`
	Image        string       `json:"image"`
	Runs         int          `json:"runs"`
	Pending      int          `json:"pending"`
	Completed    int          `json:"completed"`
	TimedOut     int          `json:"timed_out"`
	SystemErrors int          `json:"system_errors"`
	Tests        []testResult `json:"tests"`
}

type testResult struct {
	Name    string        `json:"name"`
	Failed  int           `json:"failed"`
	Runs    int           `json:"runs"`
	Rate    float64       `json:"rate"`
	Low     float64       `json:"low"` // 95% range
	High    float64       `json:"high"`
	Verdict stats.Verdict `json:"verdict"`
}

type server struct {
	db     *store.Store
	docker runner.Docker
}

func Handler(db *store.Store, docker runner.Docker) http.Handler {
	s := server{db, docker}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /campaigns", s.create)
	mux.HandleFunc("GET /campaigns/{id}", s.show)
	return mux
}

func (s server) create(w http.ResponseWriter, r *http.Request) {
	// Any web page can make a browser send a plain-text POST to this address, and
	// a campaign starts containers. Browsers must ask permission before sending
	// JSON to another site, and this server never grants it.
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return
	}
	req := campaignRequest{Runs: 100, TimeoutSeconds: 600}
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	body.DisallowUnknownFields()
	if err := body.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	switch {
	case req.Image == "":
		writeError(w, http.StatusBadRequest, "image is required")
		return
	case req.Runs < 1 || req.Runs > maxRuns:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("runs must be from 1 to %d", maxRuns))
		return
	case req.TimeoutSeconds < 1 || req.TimeoutSeconds > maxTimeout:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("timeout_seconds must be from 1 to %d", maxTimeout))
		return
	}

	imageID, err := runner.ResolveImage(r.Context(), s.docker, req.Image)
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot use image: "+err.Error())
		return
	}
	id, err := s.db.CreateCampaign(r.Context(), store.Campaign{
		Image: imageID, Command: req.Command, Report: cmp.Or(req.Report, "/tmp/report.xml"),
		Timeout: time.Duration(req.TimeoutSeconds) * time.Second, Runs: req.Runs,
	})
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Location", fmt.Sprintf("/campaigns/%d", id))
	writeJSON(w, http.StatusCreated, map[string]int64{"id": id})
}

func (s server) show(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "no such campaign")
		return
	}
	sum, err := s.db.Summary(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "no such campaign")
		return
	} else if err != nil {
		internalError(w, err)
		return
	}
	resp := campaignResponse{
		ID: sum.ID, Image: sum.Image, Runs: sum.Runs, Pending: sum.Pending(),
		Completed: sum.Completed, TimedOut: sum.TimedOut, SystemErrors: sum.SystemErrors,
		Tests: []testResult{},
	}
	for _, t := range sum.Tests {
		low, high := stats.Wilson(t.Failed, t.Runs())
		resp.Tests = append(resp.Tests, testResult{t.Name, t.Failed, t.Runs(), t.Rate(), low, high, t.Verdict()})
	}
	writeJSON(w, http.StatusOK, resp)
}

func internalError(w http.ResponseWriter, err error) {
	slog.Error("request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func writeError(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(value)
}
