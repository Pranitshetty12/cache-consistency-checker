package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/report"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

func newServer(t *testing.T, dir string) *Server {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := New(ctx, Config{DataDir: dir, CorpusDir: "../../corpus", Binary: "/no/such/app",
		Engine: engine.Config{PGURL: "postgres://a:b@127.0.0.1:1/x?sslmode=disable&connect_timeout=1", RedisAddr: "127.0.0.1:1"},
		Web:    fstest.MapFS{"index.html": {Data: []byte("<!doctype html>home")}, "a.js": {Data: []byte("1")}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); s.Wait() })
	return s
}

type change func(*http.Request)

func call(s *Server, method, path, body string, cs ...change) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Host = "127.0.0.1:8700"
	r.Header.Set("X-CCC", "1")
	for _, c := range cs {
		c(r)
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

const good = `{"scenario":"stale_fill","variant":"buggy","strategy":"random","seed":1,"runs":5,"shrink":true}`

func TestRefusesForeignRequests(t *testing.T) {
	s := newServer(t, t.TempDir())
	for name, c := range map[string]change{
		"rebinding":     func(r *http.Request) { r.Host = "evil.example" },
		"cross origin":  func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") },
		"other port":    func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:9999") },
		"simple form":   func(r *http.Request) { r.Header.Del("X-CCC") },
		"opaque origin": func(r *http.Request) { r.Header.Set("Origin", "null") },
	} {
		if w := call(s, "POST", "/api/runs", good, c); w.Code < 400 {
			t.Errorf("%s: %d", name, w.Code)
		}
	}
	if len(s.runs) != 0 {
		t.Fatal("a refused request started a run")
	}
	if w := call(s, "GET", "/", ""); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatal(w.Code, w.Header())
	}
}

func TestRefusesBadInput(t *testing.T) {
	s := newServer(t, t.TempDir())
	for _, b := range []string{"", "{", `{"scenario":"../../etc/passwd","variant":"buggy","strategy":"random","runs":1}`,
		strings.Replace(good, "buggy", "rm -rf", 1), strings.Replace(good, "random", "magic", 1), strings.Replace(good, `"runs":5`, `"runs":0`, 1),
		strings.Replace(good, `"runs":5`, `"runs":99999`, 1), strings.Replace(good, `"seed":1`, `"seed":-1`, 1), strings.Replace(good, `"seed":1`, `"command":"sh"`, 1),
		`{"scenario":"` + strings.Repeat("a", 70<<10) + `"}`} {
		if w := call(s, "POST", "/api/runs", b); w.Code < 400 || w.Code >= 500 {
			t.Errorf("%.80s: %d", b, w.Code)
		}
	}
	for _, p := range []string{"/api/runs/nope", "/api/runs/..%2f..%2fx", "/api/runs/aaaaaaaaaaaa", "/api/unknown"} {
		if w := call(s, "GET", p, ""); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

func TestStaticFilesAndScenarios(t *testing.T) {
	s := newServer(t, t.TempDir())
	if w := call(s, "GET", "/runs/abc", ""); !strings.Contains(w.Body.String(), "home") {
		t.Error("client route")
	}
	if w := call(s, "GET", "/a.js", ""); w.Header().Get("Content-Type") != "text/javascript" {
		t.Error(w.Header())
	}
	w := call(s, "GET", "/api/scenarios", "")
	var list []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list) < 12 {
		t.Fatal(len(list), err)
	}
}

// With no servers to connect to, a run must end as an ERROR, never as a pass.
func TestRunEndsAsErrorAndIsStored(t *testing.T) {
	dir := t.TempDir()
	s := newServer(t, dir)
	w := call(s, "POST", "/api/runs", good)
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var sum Summary
	json.Unmarshal(w.Body.Bytes(), &sum)
	for i := 0; ; i++ {
		var r Run
		json.Unmarshal(call(s, "GET", "/api/runs/"+sum.ID, "").Body.Bytes(), &r)
		if r.Status == "done" {
			if r.Report.Verdict != report.Error {
				t.Fatal(r.Report.Verdict)
			}
			break
		}
		if i > 300 {
			t.Fatal("still", r.Status)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if w := call(s, "POST", "/api/runs/"+sum.ID+"/cancel", ""); w.Code != 409 {
		t.Error("canceled a finished run")
	}
	if w := call(s, "POST", "/api/runs/"+sum.ID+"/replay", `{"which":"original","times":1}`); w.Code != 409 {
		t.Error("replayed a run without a finding", w.Code)
	}
	s2 := newServer(t, dir)
	if w := call(s2, "GET", "/api/runs", ""); !strings.Contains(w.Body.String(), sum.ID) {
		t.Error("not stored")
	}
	if w := call(s2, "DELETE", "/api/runs/"+sum.ID, ""); w.Code != 200 {
		t.Error(w.Code)
	}
	if fs, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(fs) != 0 {
		t.Error("file left behind")
	}
}

func TestInterruptedRunIsNotLeftRunning(t *testing.T) {
	dir := t.TempDir()
	report.Save(filepath.Join(dir, "aaaaaaaaaaaa.json"), Run{ID: "aaaaaaaaaaaa", Status: "running"})
	os.WriteFile(filepath.Join(dir, "junk.json"), []byte("{"), 0o600)
	s := newServer(t, dir)
	if r := s.runs["aaaaaaaaaaaa"]; len(s.runs) != 1 || r.Status != "canceled" {
		t.Fatalf("%+v", s.runs)
	}
}

func TestTraceDownloadAndChoices(t *testing.T) {
	s := newServer(t, t.TempDir())
	tr := &report.Trace{Format: 1, Scenario: &scenario.Scenario{Name: "s"}, Steps: []engine.Step{{N: 1}}, Violation: rules.Violation{Rule: "converges"}}
	s.runs["bbbbbbbbbbbb"] = &Run{ID: "bbbbbbbbbbbb", Status: "done", Report: &report.Report{Finding: &report.Finding{Original: tr}}}
	if w := call(s, "GET", "/api/runs/bbbbbbbbbbbb/trace?which=original", ""); w.Code != 200 || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") {
		t.Error(w.Code)
	}
	for q, code := range map[string]int{"shrunk": 409, "": 400, "x": 400} {
		if w := call(s, "GET", "/api/runs/bbbbbbbbbbbb/trace?which="+q, ""); w.Code != code {
			t.Errorf("%q: %d", q, w.Code)
		}
	}
	for _, b := range []string{`{"which":"original","times":0}`, `{"which":"original","times":21}`, `{"which":"evil","times":1}`} {
		if w := call(s, "POST", "/api/runs/bbbbbbbbbbbb/replay", b); w.Code != 400 {
			t.Errorf("%s: %d", b, w.Code)
		}
	}
}

// A reader gets its own copy of the report, so a later shrink cannot change what is being sent.
func TestGetCopiesTheReport(t *testing.T) {
	s := newServer(t, t.TempDir())
	run := &Run{ID: "cccccccccccc", Status: "done", Report: &report.Report{Verdict: report.Violation, Finding: &report.Finding{Run: 1}}}
	s.runs[run.ID] = run
	r := httptest.NewRequest("GET", "/", nil)
	r.SetPathValue("id", run.ID)
	got, err := s.get(r)
	if err != nil {
		t.Fatal(err)
	}
	run.Report.Finding = &report.Finding{Run: 2}
	if got.Report.Finding.Run != 1 {
		t.Fatal("the report is shared")
	}
}
