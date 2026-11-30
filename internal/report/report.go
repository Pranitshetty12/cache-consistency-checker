// Package report defines saved traces and reports, and prints them.
package report

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/search"
)

// MaxFile bounds traces and reports read from disk.
const MaxFile = 16 << 20

// Verdict is the overall answer of a check.
type Verdict string

// Verdicts. NoneFound never means "correct".
const (
	Violation     Verdict = "VIOLATION"
	NoneFound     Verdict = "NONE_FOUND"
	Unconfirmed   Verdict = "UNCONFIRMED"
	NotControlled Verdict = "NOT_CONTROLLED"
	Unsupported   Verdict = "UNSUPPORTED"
	Error         Verdict = "ERROR"
	Diverged      Verdict = "DIVERGED"
	Reproduced    Verdict = "REPRODUCED"
)

// ExitCode maps a verdict to a process exit code.
func (v Verdict) ExitCode() int {
	switch v {
	case NoneFound, Reproduced:
		return 0
	case Violation:
		return 1
	case NotControlled, Unsupported:
		return 4
	case Diverged:
		return 5
	case Unconfirmed:
		return 6
	}
	return 3 // ERROR and anything unknown; 2 is for bad usage
}

// Explain says what a verdict means.
func (v Verdict) Explain() string {
	switch v {
	case Violation:
		return "a rule was broken and the schedule replayed"
	case NoneFound:
		return "none found within this budget; this does not mean the app is correct"
	case Unconfirmed:
		return "a rule was broken once but the schedule did not replay, so it does not count"
	case NotControlled:
		return "the app did something the proxies cannot control, so no answer is given"
	case Unsupported:
		return "the app used traffic outside the supported subset"
	case Diverged:
		return "the app behaved differently from the trace, so this is neither a pass nor a fail"
	case Reproduced:
		return "the saved schedule broke the same rule again"
	}
	return "the check could not be completed"
}

// Trace is a saved schedule. It carries the scenario, so only the app is needed to replay it.
type Trace struct {
	Format     int                `json:"format"`
	Scenario   *scenario.Scenario `json:"scenario"`
	Steps      []engine.Step      `json:"steps"`
	Violation  rules.Violation    `json:"violation"`
	History    rules.History      `json:"history"`
	Directives []search.Directive `json:"directives,omitempty"`
	OneMinimal bool               `json:"one_minimal"`
}

// IDs lists the events to follow.
func (t *Trace) IDs() []string {
	var out []string
	for _, s := range t.Steps {
		out = append(out, s.Event.ID())
	}
	return out
}

// Switches counts how often the schedule changes from one request to another before the first
// has finished, plus the faults in it.
func (t *Trace) Switches() int {
	ended := map[string]bool{}
	n, last := 0, ""
	for _, s := range t.Steps {
		if s.Event.Fault() {
			n++
		}
		if l := s.Event.Lane; l != "" {
			if last != "" && last != l && !ended[last] {
				n++
			}
			last = l
		}
		for _, e := range s.Ended {
			ended[e] = true
		}
	}
	return n
}

// Replays counts confirmation runs.
type Replays struct {
	Reproduced int    `json:"reproduced"`
	Tried      int    `json:"tried"`
	Detail     string `json:"detail,omitempty"` // why the first failed replay failed
}

// Finding is a broken rule.
type Finding struct {
	Confirmed   bool    `json:"confirmed"`
	Run         int     `json:"run"`
	AfterMS     float64 `json:"after_ms"`
	Original    *Trace  `json:"original"`
	Shrunk      *Trace  `json:"shrunk,omitempty"`
	ShrinkRuns  int     `json:"shrink_runs"`
	ShrinkNote  string  `json:"shrink_note,omitempty"`
	Replays     Replays `json:"replays"`
	ShrunkPlays Replays `json:"shrunk_replays"`
}

// Report is the result of one check.
type Report struct {
	Format    int                `json:"format"`
	ID        string             `json:"id,omitempty"`
	Created   time.Time          `json:"created"`
	Verdict   Verdict            `json:"verdict"`
	Meaning   string             `json:"meaning"`
	Detail    string             `json:"detail,omitempty"`
	Scenario  *scenario.Scenario `json:"scenario"`
	App       string             `json:"app"`
	Strategy  string             `json:"strategy"`
	Seed      uint64             `json:"seed"`
	MaxRuns   int                `json:"max_runs"`
	MaxMS     int64              `json:"max_ms"`
	Runs      int                `json:"runs"`
	Pruned    int                `json:"pruned"`
	Distinct  int                `json:"distinct"`
	Orders    int                `json:"orders"`
	Exhausted bool               `json:"exhausted"`
	ElapsedMS float64            `json:"elapsed_ms"`
	Notes     []string           `json:"notes,omitempty"`
	Progress  []search.Progress  `json:"progress,omitempty"`
	Finding   *Finding           `json:"finding,omitempty"`
}

var secretRE = regexp.MustCompile(`(?i)\b(authorization["'\s:=]+(?:bearer|basic)|password|passwd|pwd|secret|token|api[_-]?key|authorization|bearer)\b(["']?\s*[:=,]?\s*["']?)([^\s"',}\]]{3,})`)

// Redact hides values that look like secrets.
func Redact(s string) string { return secretRE.ReplaceAllString(s, "$1$2[redacted]") }

// RedactSteps returns steps that are safe to save.
func RedactSteps(in []engine.Step) []engine.Step {
	out := make([]engine.Step, len(in))
	for i, s := range in {
		s.Event.Text = Redact(s.Event.Text)
		s.Reply = Redact(s.Reply)
		c := map[string]string{}
		for k, v := range s.Cache {
			c[k] = Redact(v)
		}
		s.Cache = c
		out[i] = s
	}
	return out
}

// Save writes v as JSON, replacing the file in one step.
func Save(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	defer os.Remove(tmp) // gone already after a successful rename
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func load(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return err
	}
	if len(b) > MaxFile {
		return errors.New("file too large")
	}
	return json.Unmarshal(b, v)
}

// LoadTrace reads a trace.
func LoadTrace(path string) (*Trace, error) {
	var t Trace
	if err := load(path, &t); err != nil {
		return nil, fmt.Errorf("trace: %w", err)
	}
	if t.Format != 1 || t.Scenario == nil || len(t.Steps) == 0 || t.Violation.Rule == "" {
		return nil, errors.New("trace: not a format 1 trace")
	}
	return &t, nil
}

// LoadReport reads a report.
func LoadReport(path string) (*Report, error) {
	var r Report
	if err := load(path, &r); err != nil {
		return nil, fmt.Errorf("report: %w", err)
	}
	if r.Format != 1 || r.Scenario == nil {
		return nil, errors.New("report: not a format 1 report")
	}
	return &r, nil
}

// Text prints a report for a terminal.
func (r *Report) Text() string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	p("%s  %s", r.Verdict, r.Meaning)
	p("scenario %s, strategy %s, seed %d", r.Scenario.Name, r.Strategy, r.Seed)
	p("%d schedules run, %d pruned, %d distinct, %.1f s%s", r.Runs, r.Pruned, r.Distinct, r.ElapsedMS/1000, map[bool]string{true: ", every schedule in the model was covered"}[r.Exhausted])
	if r.Detail != "" {
		p("%s", r.Detail)
	}
	for _, n := range r.Notes {
		p("note: %s", n)
	}
	if f := r.Finding; f != nil {
		t := f.Original
		p("\nfound in run %d, replayed %d of %d times", f.Run, f.Replays.Reproduced, f.Replays.Tried)
		if f.Shrunk != nil {
			t = f.Shrunk
			p("shrunk from %d to %d events and from %d to %d requests (%s), replayed %d of %d times",
				len(f.Original.Steps), len(t.Steps), len(f.Original.Scenario.Requests), len(t.Scenario.Requests), f.ShrinkNote, f.ShrunkPlays.Reproduced, f.ShrunkPlays.Tried)
		}
		p("rule %s on %s: %s\n", t.Violation.Rule, t.Violation.Object, t.Violation.Reason)
		b.WriteString(t.Text())
	}
	return b.String()
}

// Text prints the schedule, one event per line.
func (t *Trace) Text() string {
	var b strings.Builder
	for _, s := range t.Steps {
		who := s.Event.Lane
		if who == "" {
			who = "-"
		}
		fmt.Fprintf(&b, "%3d  %-8s %-11s %s", s.N, who, s.Event.Kind, s.Event.Text)
		if s.Reply != "" {
			fmt.Fprintf(&b, "  ->  %s", s.Reply)
		}
		if s.Note != "" {
			fmt.Fprintf(&b, "  (%s)", s.Note)
		}
		if len(s.Ended) > 0 {
			fmt.Fprintf(&b, "  [%s done]", strings.Join(s.Ended, ", "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// Markdown prints a report for a pull request.
func (r *Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s: %s\n\n%s.\n\n| Strategy | Seed | Schedules | Distinct | Time |\n|---|---|---|---|---|\n| %s | %d | %d | %d | %.1f s |\n",
		r.Scenario.Name, r.Verdict, r.Meaning, r.Strategy, r.Seed, r.Runs, r.Distinct, r.ElapsedMS/1000)
	if r.Detail != "" {
		fmt.Fprintf(&b, "\n%s\n", r.Detail)
	}
	if f := r.Finding; f != nil {
		t := f.Original
		if f.Shrunk != nil {
			t = f.Shrunk
		}
		fmt.Fprintf(&b, "\n**%s** on `%s`: %s\n\nReplayed %d of %d times.\n\n```\n%s```\n", t.Violation.Rule, t.Violation.Object, t.Violation.Reason, f.Replays.Reproduced, f.Replays.Tried, strings.ReplaceAll(t.Text(), "```", "'''"))
	}
	return b.String()
}
