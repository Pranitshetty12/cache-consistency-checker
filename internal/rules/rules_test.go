package rules

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

func s(v string) *string { return &v }

// versions builds a timeline: a at 0, b at 5, c at 9.
func versions() map[string][]Version {
	return map[string][]Version{"x": {{s("a"), 0}, {s("b"), 5}, {s("c"), 9}}}
}

func read(id, client, val string, start, end int) Read {
	r := Read{Request: id, Client: client, Object: "x", Start: start, End: end}
	if val != "" {
		r.Value = s(val)
	}
	return r
}

func TestRules(t *testing.T) {
	wb := Write{Request: "w", Client: "me", Object: "x", Value: s("b"), Start: 3, End: 6, Acked: true}
	lost := Write{Request: "bad", Client: "me", Object: "x", Value: s("rolled"), Start: 1, End: 4}
	unacked := wb
	unacked.Acked = false
	for _, c := range []struct {
		name  string
		rule  scenario.Rule
		h     History
		want  string // substring of the reason; empty means legal
		reads string // the read that must be blamed
	}{
		{"converges: equal", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", true, s("c"), s("c")}}}, "", ""},
		{"converges: key absent", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", false, nil, s("c")}}}, "", ""},
		{"converges: both no row", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", true, nil, nil}}}, "", ""},
		{"converges: stale", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", true, s("a"), s("c")}}}, `cache holds "a" but the database holds "c"`, ""},
		{"converges: negative entry", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", true, nil, s("c")}}}, "(no row)", ""},
		{"converges: deleted row still cached", scenario.Rule{Name: scenario.Converges}, History{Finals: []Final{{"x", true, s("c"), nil}}}, "(no row)", ""},

		{"valid: current", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "b", 5, 6)}}, "", ""},
		{"valid: old but real", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "a", 20, 21)}}, "", ""},
		{"valid: committed during the read", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "b", 2, 5)}}, "", ""},
		{"valid: before commit", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "b", 2, 4)}, Writes: []Write{wb}}, "only later, at event 5", "r"},
		{"valid: rolled back", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "rolled", 2, 4)}, Writes: []Write{lost}}, "never committed", "r"},
		{"valid: never existed", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "zzz", 2, 4)}}, "no request ever wrote", "r"},
		{"valid: absent though always present", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "", 2, 4)}}, "(no row)", "r"},
		{"valid: incomplete history skips written values", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "rolled", 2, 4)}, Writes: []Write{lost}, Incomplete: true}, "", ""},
		{"valid: incomplete history still reports impossible values", scenario.Rule{Name: scenario.ValidValues}, History{Reads: []Read{read("r", "me", "zzz", 2, 4)}, Incomplete: true}, "no request ever wrote", "r"},

		{"ryw: sees own write", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "me", "b", 7, 8)}, Writes: []Write{wb}}, "", ""},
		{"ryw: sees newer", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "me", "c", 9, 10)}, Writes: []Write{wb}}, "", ""},
		{"ryw: overlapping read may be old", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "me", "a", 6, 8)}, Writes: []Write{wb}}, "", ""},
		{"ryw: other client may be old", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "you", "a", 7, 8)}, Writes: []Write{wb}}, "", ""},
		{"ryw: not acknowledged", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "me", "a", 7, 8)}, Writes: []Write{unacked}}, "", ""},
		{"ryw: broken", scenario.Rule{Name: scenario.ReadYourWrites}, History{Reads: []Read{read("r", "me", "a", 7, 8)}, Writes: []Write{wb}}, `read the older "a"`, "r"},

		{"monotonic: forward", scenario.Rule{Name: scenario.MonotonicReads}, History{Reads: []Read{read("r1", "me", "a", 1, 2), read("r2", "me", "c", 10, 11)}}, "", ""},
		{"monotonic: same", scenario.Rule{Name: scenario.MonotonicReads}, History{Reads: []Read{read("r1", "me", "b", 6, 7), read("r2", "me", "b", 10, 11)}}, "", ""},
		{"monotonic: overlapping", scenario.Rule{Name: scenario.MonotonicReads}, History{Reads: []Read{read("r1", "me", "b", 6, 10), read("r2", "me", "a", 8, 11)}}, "", ""},
		{"monotonic: other client", scenario.Rule{Name: scenario.MonotonicReads}, History{Reads: []Read{read("r1", "me", "b", 6, 7), read("r2", "you", "a", 8, 11)}}, "", ""},
		{"monotonic: backwards", scenario.Rule{Name: scenario.MonotonicReads}, History{Reads: []Read{read("r1", "me", "b", 6, 7), read("r2", "me", "a", 8, 11)}}, `then read the older "a"`, "r2"},

		{"stale: at the limit", scenario.Rule{Name: scenario.BoundedStaleness, MaxEvents: 3}, History{Reads: []Read{read("r", "me", "a", 8, 9)}}, "", ""},
		{"stale: current", scenario.Rule{Name: scenario.BoundedStaleness}, History{Reads: []Read{read("r", "me", "c", 50, 51)}}, "", ""},
		{"stale: replaced during the read", scenario.Rule{Name: scenario.BoundedStaleness}, History{Reads: []Read{read("r", "me", "a", 5, 9)}}, "", ""},
		{"stale: over the limit", scenario.Rule{Name: scenario.BoundedStaleness, MaxEvents: 3}, History{Reads: []Read{read("r", "me", "a", 9, 10)}}, "4 events old, the limit is 3", "r"},
	} {
		c.h.Versions = versions()
		got := Check([]scenario.Rule{c.rule}, c.h)
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: legal history reported: %+v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || !strings.Contains(got[0].Reason, c.want) || got[0].Request != c.reads || got[0].Rule != c.rule.Name {
			t.Errorf("%s: got %+v", c.name, got)
		}
	}
}

// Property: a system that always reads the newest committed value is legal under every rule,
// and reading a replaced value always breaks zero-event staleness.
func TestRandomHistories(t *testing.T) {
	all := []scenario.Rule{{Name: scenario.ValidValues}, {Name: scenario.ReadYourWrites}, {Name: scenario.MonotonicReads}, {Name: scenario.BoundedStaleness}}
	for seed := int64(0); seed < 500; seed++ {
		r := rand.New(rand.NewSource(seed))
		vs := []Version{{s("v0"), 0}}
		h := History{}
		var stale bool
		step := 1
		for i := 1; i < 12; i++ {
			client := fmt.Sprint(r.Intn(3))
			if r.Intn(2) == 0 {
				v := s(fmt.Sprintf("v%d", i))
				vs = append(vs, Version{v, step + 1})
				h.Writes = append(h.Writes, Write{Request: fmt.Sprint(i), Client: client, Object: "x", Value: v, Start: step, End: step + 2, Acked: true})
			} else {
				pick := len(vs) - 1
				if seed%2 == 1 && r.Intn(4) == 0 {
					pick = r.Intn(len(vs))
				}
				stale = stale || pick != len(vs)-1
				h.Reads = append(h.Reads, Read{Request: fmt.Sprint(i), Client: client, Object: "x", Value: vs[pick].Value, Start: step, End: step + 2})
			}
			step += 3
		}
		h.Versions = map[string][]Version{"x": vs}
		got := Check(all, h)
		if stale != (len(got) > 0) {
			t.Fatalf("seed %d: stale=%v got %+v", seed, stale, got)
		}
	}
}
