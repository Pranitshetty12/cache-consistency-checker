package report

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/engine"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/rules"
	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

func TestExitCodesAndMeanings(t *testing.T) {
	for v, code := range map[Verdict]int{NoneFound: 0, Reproduced: 0, Violation: 1, Error: 3, NotControlled: 4, Unsupported: 4, Diverged: 5, Unconfirmed: 6, "SOMETHING_NEW": 3} {
		if v.ExitCode() != code || v.Explain() == "" {
			t.Errorf("%s: %d", v, v.ExitCode())
		}
	}
	if !strings.Contains(NoneFound.Explain(), "within this budget") || strings.Contains(NoneFound.Explain(), "is correct.") {
		t.Error(NoneFound.Explain())
	}
}

func TestRedact(t *testing.T) {
	for _, in := range []string{`password=hunter2`, `{"password":"hunter2"}`, `Authorization: Bearer hunter2`, "token hunter2", `api_key='hunter2'`} {
		if out := Redact(in); strings.Contains(out, "hunter2") {
			t.Errorf("%q -> %q", in, out)
		}
	}
	if in := "select value from items where id=$1 [1]"; Redact(in) != in {
		t.Error("changed ordinary text")
	}
	s := []engine.Step{{Event: engine.Event{Text: "set s password=hunter2"}, Reply: "token=hunter2", Cache: map[string]string{"k": "secret:hunter2"}}}
	r := RedactSteps(s)
	if strings.Contains(r[0].Event.Text+r[0].Reply+r[0].Cache["k"], "hunter2") || !strings.Contains(s[0].Cache["k"], "hunter2") {
		t.Errorf("%+v", r)
	}
}

func trace() *Trace {
	st := func(n int, kind, lane string, ended ...string) engine.Step {
		return engine.Step{N: n, Event: engine.Event{Kind: kind, Lane: lane, N: n, Text: "x"}, Ended: ended}
	}
	return &Trace{Format: 1, Scenario: &scenario.Scenario{Name: "s"}, Violation: rules.Violation{Rule: "converges", Object: "o", Reason: "why"},
		Steps: []engine.Step{st(1, "start", "a"), st(2, "start", "b"), st(3, "op", "b", "b"), st(4, "op", "a"), st(5, "crash", "", "a")}}
}

func TestSaveLoadAndText(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "t.json")
	if err := Save(p, trace()); err != nil {
		t.Fatal(err)
	}
	tr, err := LoadTrace(p)
	if err != nil || len(tr.IDs()) != 5 {
		t.Fatal(err)
	}
	if tr.Switches() != 2 { // a->b before a finished, and one crash; b->a came after b finished
		t.Fatal(tr.Switches())
	}
	rep := &Report{Format: 1, Verdict: Violation, Meaning: Violation.Explain(), Scenario: tr.Scenario, Finding: &Finding{Original: tr, Replays: Replays{Reproduced: 5, Tried: 5}}}
	for _, out := range []string{rep.Text(), rep.Markdown()} {
		if !strings.Contains(out, "VIOLATION") || !strings.Contains(out, "why") || !strings.Contains(out, "5 of 5") {
			t.Error(out)
		}
	}
	rp := filepath.Join(dir, "r.json")
	if err := Save(rp, rep); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReport(rp); err != nil {
		t.Fatal(err)
	}
}

func TestBadFilesRejected(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"empty": "", "other": "{}", "list": "[]", "format": `{"format":2}`} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(body), 0o600)
		if _, err := LoadTrace(p); err == nil {
			t.Errorf("trace %s accepted", name)
		}
		if _, err := LoadReport(p); err == nil {
			t.Errorf("report %s accepted", name)
		}
	}
	big := filepath.Join(dir, "big")
	f, _ := os.Create(big)
	f.Truncate(MaxFile + 1)
	f.Close()
	if _, err := LoadTrace(big); err == nil {
		t.Error("huge file accepted")
	}
}
