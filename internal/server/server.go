// Package server is the dashboard's HTTP API. It runs one job at a time and only the corpus
// apps that ship with the checker, so a browser can never choose a program to run.
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/corpus"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/checker"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

// Limits.
const (
	maxQueued  = 10
	maxRuns    = 2000
	maxReplays = 20
	maxStored  = 200
)

// Config configures the dashboard.
type Config struct {
	DataDir   string
	CorpusDir string // holds scenarios/
	Binary    string // corpusapp
	Engine    engine.Config
	Web       fs.FS
}

// ReplayRun is one replay asked for in the dashboard.
type ReplayRun struct {
	At      time.Time      `json:"at"`
	Which   string         `json:"which"`
	Verdict report.Verdict `json:"verdict"`
	Detail  string         `json:"detail"`
	Replays report.Replays `json:"replays"`
}

// Run is one stored run.
type Run struct {
	ID       string           `json:"id"`
	Created  time.Time        `json:"created"`
	Scenario string           `json:"scenario"`
	Title    string           `json:"title"`
	Variant  string           `json:"variant"`
	Strategy string           `json:"strategy"`
	Seed     uint64           `json:"seed"`
	MaxRuns  int              `json:"max_runs"`
	Shrink   bool             `json:"shrink"`
	Status   string           `json:"status"` // queued, running, done, canceled
	Phase    string           `json:"phase"`
	Live     *search.Progress `json:"live,omitempty"`
	Report   *report.Report   `json:"report,omitempty"`
	Replays  []ReplayRun      `json:"replays"`

	cancel context.CancelFunc
}

// Summary is a run without its traces.
type Summary struct {
	Run
	Verdict  report.Verdict `json:"verdict,omitempty"`
	Runs     int            `json:"runs"`
	Rule     string         `json:"rule,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	FoundRun int            `json:"found_run,omitempty"`
	Before   int            `json:"steps_before,omitempty"`
	After    int            `json:"steps_after,omitempty"`
}

// Server serves the dashboard.
type Server struct {
	cfg  Config
	ctx  context.Context
	mu   sync.Mutex
	runs map[string]*Run
	slot chan struct{}
	wg   sync.WaitGroup
}

// New loads stored runs. Runs that were active when the server stopped are marked canceled.
func New(ctx context.Context, cfg Config) (*Server, error) {
	s := &Server{cfg: cfg, ctx: ctx, runs: map[string]*Run{}, slot: make(chan struct{}, 1)}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(cfg.DataDir, "*.json"))
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		var r Run
		if json.Unmarshal(b, &r) != nil || !idRE.MatchString(r.ID) {
			continue
		}
		if r.Status == "queued" || r.Status == "running" {
			r.Status, r.Phase = "canceled", "the server stopped"
			if r.Report != nil {
				r.Status, r.Phase = "done", ""
			}
		}
		s.runs[r.ID] = &r
	}
	return s, nil
}

// Wait waits for running jobs after the context ended.
func (s *Server) Wait() { s.wg.Wait() }

var idRE = regexp.MustCompile(`^[0-9a-f]{12}$`)

type apiError struct {
	code int
	msg  string
}

func (e apiError) Error() string { return e.msg }

func bad(code int, f string, a ...any) error { return apiError{code, fmt.Sprintf(f, a...)} }

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, fn func(r *http.Request) (int, any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			code, body, err := fn(r)
			if err != nil {
				code = http.StatusInternalServerError
				msg := "internal error"
				var ae apiError
				if errors.As(err, &ae) {
					code, msg = ae.code, ae.msg
				} else {
					fmt.Fprintln(os.Stderr, pattern, report.Redact(err.Error()))
				}
				body = map[string]string{"error": msg}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(body)
		})
	}
	api("GET /api/health", func(*http.Request) (int, any, error) { return 200, map[string]bool{"ok": true}, nil })
	api("GET /api/scenarios", s.scenarios)
	api("GET /api/runs", s.list)
	api("POST /api/runs", s.start)
	api("GET /api/runs/{id}", func(r *http.Request) (int, any, error) {
		run, err := s.get(r)
		return 200, run, err
	})
	api("DELETE /api/runs/{id}", s.remove)
	api("POST /api/runs/{id}/cancel", s.cancelRun)
	api("POST /api/runs/{id}/replay", s.replay)
	api("POST /api/runs/{id}/shrink", s.shrink)
	mux.HandleFunc("GET /api/runs/{id}/trace", s.trace)
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"error":"not found"}`, 404) })
	mux.HandleFunc("/", s.static)
	return guard(mux)
}

// guard refuses requests that did not come from this dashboard in a local browser.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		host := r.Host
		if hn, _, err := net.SplitHostPort(host); err == nil {
			host = hn
		}
		if host != "localhost" && host != "127.0.0.1" && host != "[::1]" && host != "::1" {
			http.Error(w, "unknown host", http.StatusMisdirectedRequest) // stops DNS rebinding
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" {
				if u, err := url.Parse(o); err != nil || u.Host != r.Host {
					http.Error(w, "cross-origin request", http.StatusForbidden)
					return
				}
			}
			if r.Header.Get("X-CCC") != "1" {
				http.Error(w, "missing X-CCC header", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	if f, err := fs.Stat(s.cfg.Web, name); err != nil || f.IsDir() {
		name = "index.html" // client-side routes
	}
	b, err := fs.ReadFile(s.cfg.Web, name)
	if err != nil {
		http.Error(w, "the dashboard is not built; run npm run build in web/", http.StatusNotFound)
		return
	}
	types := map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript", ".css": "text/css", ".svg": "image/svg+xml"}
	if t := types[filepath.Ext(name)]; t != "" {
		w.Header().Set("Content-Type", t)
	}
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Write(b)
}

func (s *Server) load(name string) (*scenario.Scenario, corpus.Spec, error) {
	for _, sp := range corpus.All() {
		if sp.Name == name {
			scn, err := scenario.Load(filepath.Join(s.cfg.CorpusDir, "scenarios", name+".yaml"))
			return scn, sp, err
		}
	}
	return nil, corpus.Spec{}, bad(404, "unknown scenario %q", name)
}

func (s *Server) scenarios(*http.Request) (int, any, error) {
	type item struct {
		Name        string          `json:"name"`
		Title       string          `json:"title"`
		Description string          `json:"description"`
		HeldOut     bool            `json:"held_out"`
		Requests    int             `json:"requests"`
		Rules       []scenario.Rule `json:"rules"`
		Faults      scenario.Faults `json:"faults"`
	}
	out := []item{}
	for _, sp := range corpus.All() {
		scn, _, err := s.load(sp.Name)
		if err != nil {
			return 0, nil, err
		}
		out = append(out, item{sp.Name, sp.Title, scn.Description, sp.HeldOut, len(scn.Requests), scn.Rules, scn.Faults})
	}
	return 200, out, nil
}

func summarize(r *Run) Summary {
	c := Summary{Run: *r}
	if rep := r.Report; rep != nil {
		c.Verdict, c.Runs = rep.Verdict, rep.Runs
		if f := rep.Finding; f != nil {
			c.Rule, c.Reason, c.FoundRun, c.Before = f.Original.Violation.Rule, f.Original.Violation.Reason, f.Run, len(f.Original.Steps)
			if f.Shrunk != nil {
				c.After = len(f.Shrunk.Steps)
			}
		}
	} else if r.Live != nil {
		c.Runs = r.Live.Runs
	}
	c.Report, c.Run.Replays = nil, nil
	return c
}

func (s *Server) list(*http.Request) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Summary{}
	for _, r := range s.runs {
		out = append(out, summarize(r))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.After(out[j].Created)
		}
		return out[i].ID > out[j].ID
	})
	return 200, out, nil
}

// find must be called with the lock held.
func (s *Server) find(r *http.Request) (*Run, error) {
	id := r.PathValue("id")
	run := s.runs[id]
	if !idRE.MatchString(id) || run == nil {
		return nil, bad(404, "no such run")
	}
	return run, nil
}

func (s *Server) get(r *http.Request) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.find(r)
	if err != nil {
		return Run{}, err
	}
	c := *run
	c.Replays = append([]ReplayRun{}, run.Replays...)
	if run.Report != nil { // the copy is encoded after the lock is released
		rep := *run.Report
		c.Report = &rep
	}
	return c, nil
}

func decode(r *http.Request, v any) error {
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return bad(400, "bad request body: %v", err)
	}
	return nil
}

func (s *Server) start(r *http.Request) (int, any, error) {
	in := struct {
		Scenario string `json:"scenario"`
		Variant  string `json:"variant"`
		Strategy string `json:"strategy"`
		Seed     uint64 `json:"seed"`
		Runs     int    `json:"runs"`
		Shrink   bool   `json:"shrink"`
	}{}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	scn, spec, err := s.load(in.Scenario)
	if err != nil {
		return 0, nil, err
	}
	if in.Variant != "buggy" && in.Variant != "fixed" {
		return 0, nil, bad(400, "variant must be buggy or fixed")
	}
	if in.Strategy != search.Random && in.Strategy != search.PCT && in.Strategy != search.Exhaustive {
		return 0, nil, bad(400, "strategy must be random, pct or exhaustive")
	}
	if in.Runs < 1 || in.Runs > maxRuns {
		return 0, nil, bad(400, "runs must be 1 to %d", maxRuns)
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return 0, nil, err
	}
	run := &Run{ID: hex.EncodeToString(b), Created: time.Now().UTC(), Scenario: scn.Name, Title: spec.Title, Variant: in.Variant,
		Strategy: in.Strategy, Seed: in.Seed, MaxRuns: in.Runs, Shrink: in.Shrink, Status: "queued", Replays: []ReplayRun{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	queued := 0
	for _, x := range s.runs {
		if x.Status == "queued" || x.Status == "running" {
			queued++
		}
	}
	if queued >= maxQueued {
		return 0, nil, bad(429, "too many runs are waiting")
	}
	if len(s.runs) >= maxStored {
		return 0, nil, bad(409, "there are %d stored runs; delete some first", len(s.runs))
	}
	s.runs[run.ID] = run
	s.job(run, "starting", func(ctx context.Context) {
		o := checker.Options{Strategy: run.Strategy, Seed: run.Seed, MaxRuns: run.MaxRuns,
			Progress: func(p search.Progress) { s.edit(run, func() { run.Live = &p }) },
			Phase:    func(ph string) { s.edit(run, func() { run.Phase = ph }) }}
		if run.Shrink {
			o.ShrinkRuns = 300
		}
		rep, err := checker.Check(ctx, s.engine(run), scn, o)
		s.edit(run, func() {
			if err == nil {
				rep.ID = run.ID
				run.Report = rep
			}
		})
	})
	return 202, summarize(run), nil
}

func (s *Server) engine(run *Run) engine.Config {
	c := s.cfg.Engine
	c.App = []string{s.cfg.Binary, "-app", run.Scenario, "-variant", run.Variant}
	c.Reuse = true
	return c
}

func (s *Server) edit(r *Run, f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// job runs fn when the single slot is free. It must be called with the lock held.
func (s *Server) job(run *Run, phase string, fn func(context.Context)) {
	ctx, cancel := context.WithCancel(s.ctx)
	run.cancel, run.Status, run.Phase = cancel, "queued", "waiting for another run"
	s.save(run)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer cancel()
		select {
		case s.slot <- struct{}{}:
			defer func() { <-s.slot }()
			s.edit(run, func() { run.Status, run.Phase = "running", phase })
			if ctx.Err() == nil {
				fn(ctx)
			}
		case <-ctx.Done():
		}
		s.edit(run, func() {
			run.Status, run.Phase, run.cancel = "done", "", nil
			if ctx.Err() != nil {
				run.Phase = "canceled"
				if run.Report == nil {
					run.Status = "canceled"
				}
			}
			if s.runs[run.ID] == run {
				s.save(run)
			}
		})
	}()
}

// save must be called with the lock held.
func (s *Server) save(run *Run) {
	if err := report.Save(filepath.Join(s.cfg.DataDir, run.ID+".json"), run); err != nil {
		fmt.Fprintln(os.Stderr, "saving run:", err)
	}
}

func (s *Server) cancelRun(r *http.Request) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.find(r)
	if err != nil {
		return 0, nil, err
	}
	if run.cancel == nil {
		return 0, nil, bad(409, "the run is not active")
	}
	run.cancel()
	return 200, summarize(run), nil
}

func (s *Server) remove(r *http.Request) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.find(r)
	if err != nil {
		return 0, nil, err
	}
	if run.cancel != nil {
		return 0, nil, bad(409, "cancel the run first")
	}
	if err := os.Remove(filepath.Join(s.cfg.DataDir, run.ID+".json")); err != nil && !os.IsNotExist(err) {
		return 0, nil, err
	}
	delete(s.runs, run.ID)
	return 200, map[string]bool{"ok": true}, nil
}

func pickTrace(run *Run, which string) (*report.Trace, error) {
	if run.Report == nil || run.Report.Finding == nil {
		return nil, bad(409, "the run has no finding")
	}
	switch f := run.Report.Finding; which {
	case "original":
		return f.Original, nil
	case "shrunk":
		if f.Shrunk == nil {
			return nil, bad(409, "the finding has not been shrunk")
		}
		return f.Shrunk, nil
	}
	return nil, bad(400, "which must be original or shrunk")
}

func (s *Server) replay(r *http.Request) (int, any, error) {
	in := struct {
		Which string `json:"which"`
		Times int    `json:"times"`
	}{}
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	if in.Times < 1 || in.Times > maxReplays {
		return 0, nil, bad(400, "times must be 1 to %d", maxReplays)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.find(r)
	if err != nil {
		return 0, nil, err
	}
	if run.cancel != nil {
		return 0, nil, bad(409, "the run is active")
	}
	t, err := pickTrace(run, in.Which)
	if err != nil {
		return 0, nil, err
	}
	s.job(run, "replaying", func(ctx context.Context) {
		v, d, n := checker.Replay(ctx, s.engine(run), t, in.Times)
		if ctx.Err() != nil {
			return
		}
		s.edit(run, func() {
			n.Detail = report.Redact(n.Detail)
			run.Replays = append(run.Replays, ReplayRun{time.Now().UTC(), in.Which, v, report.Redact(d), n})
		})
	})
	return 202, summarize(run), nil
}

func (s *Server) shrink(r *http.Request) (int, any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, err := s.find(r)
	if err != nil {
		return 0, nil, err
	}
	if run.cancel != nil {
		return 0, nil, bad(409, "the run is active")
	}
	t, err := pickTrace(run, "original")
	if err != nil {
		return 0, nil, err
	}
	s.job(run, "shrinking", func(ctx context.Context) {
		f := *run.Report.Finding
		err := checker.ShrinkFinding(ctx, s.engine(run), t, &f, 300)
		if ctx.Err() != nil {
			return
		}
		s.edit(run, func() {
			if err != nil {
				f.ShrinkNote = "not shrunk: " + report.Redact(err.Error())
			}
			run.Report.Finding = &f
		})
	})
	return 202, summarize(run), nil
}

func (s *Server) trace(w http.ResponseWriter, r *http.Request) {
	run, err := s.get(r)
	var t *report.Trace
	if err == nil {
		t, err = pickTrace(&run, r.URL.Query().Get("which"))
	}
	if err != nil {
		code := 500
		var ae apiError
		if errors.As(err, &ae) {
			code = ae.code
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="trace-`+run.ID+`.json"`)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(t)
}
