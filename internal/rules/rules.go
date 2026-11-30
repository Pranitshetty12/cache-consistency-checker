// Package rules decides whether a history of reads and writes obeys a consistency rule.
// docs/CONSISTENCY_RULES.md holds the written definitions these functions implement.
package rules

import (
	"fmt"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

// Read is one observation a client made. Start and End are scheduled-event numbers: the
// request began during event Start and its response arrived during event End.
type Read struct {
	Request string  `json:"request"`
	Client  string  `json:"client"`
	Object  string  `json:"object"`
	Value   *string `json:"value"`
	Start   int     `json:"start"`
	End     int     `json:"end"`
}

// Write is one intended change. Acked means the client saw a success response.
type Write struct {
	Request string  `json:"request"`
	Client  string  `json:"client"`
	Object  string  `json:"object"`
	Value   *string `json:"value"`
	Start   int     `json:"start"`
	End     int     `json:"end"`
	Acked   bool    `json:"acked"`
}

// Version is a value that became the committed value of an object at event Step.
type Version struct {
	Value *string `json:"value"`
	Step  int     `json:"step"`
}

// Final is an object's state after all work finished.
type Final struct {
	Object string  `json:"object"`
	Cached bool    `json:"cached"` // the key exists
	Cache  *string `json:"cache"`
	DB     *string `json:"db"`
}

// History is everything the rules look at.
type History struct {
	Reads    []Read               `json:"reads"`
	Writes   []Write              `json:"writes"`
	Versions map[string][]Version `json:"versions"`
	Finals   []Final              `json:"finals"`
	// Incomplete is set by stress runs, which may miss a version that was replaced at once.
	// A read of a value that is not a known version is then skipped instead of reported,
	// unless no request could have written it.
	Incomplete bool `json:"incomplete,omitempty"`
}

// Violation is one broken rule.
type Violation struct {
	Rule    string  `json:"rule"`
	Object  string  `json:"object"`
	Request string  `json:"request,omitempty"` // the read that broke it
	Step    int     `json:"step"`              // the event at which it became visible
	Value   *string `json:"value"`
	Reason  string  `json:"reason"`
}

// Same reports whether two violations are the same bug for replay and shrinking.
func (v Violation) Same(o Violation) bool { return v.Rule == o.Rule && v.Object == o.Object }

// Show prints a value.
func Show(v *string) string {
	if v == nil {
		return "(no row)"
	}
	return fmt.Sprintf("%q", *v)
}

func eq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// Check evaluates the rules and returns every violation.
func Check(rs []scenario.Rule, h History) []Violation {
	var out []Violation
	for _, r := range rs {
		switch r.Name {
		case scenario.Converges:
			out = append(out, converges(h)...)
		case scenario.ValidValues:
			out = append(out, validValues(h)...)
		case scenario.ReadYourWrites:
			out = append(out, readYourWrites(h)...)
		case scenario.MonotonicReads:
			out = append(out, monotonicReads(h)...)
		case scenario.BoundedStaleness:
			out = append(out, boundedStaleness(h, r.MaxEvents)...)
		}
	}
	return out
}

func converges(h History) []Violation {
	var out []Violation
	for _, f := range h.Finals {
		if f.Cached && !eq(f.Cache, f.DB) {
			step := 0
			for _, v := range h.Versions[f.Object] {
				step = v.Step
			}
			out = append(out, Violation{Rule: scenario.Converges, Object: f.Object, Step: step, Value: f.Cache,
				Reason: fmt.Sprintf("all work has finished, the cache holds %s but the database holds %s", Show(f.Cache), Show(f.DB))})
		}
	}
	return out
}

// newest returns the last version with the value that was committed by the given event, or -1.
func newest(vs []Version, value *string, by int) int {
	for i := len(vs) - 1; i >= 0; i-- {
		if vs[i].Step <= by && eq(vs[i].Value, value) {
			return i
		}
	}
	return -1
}

// oldest returns the first version with the value that was committed by the given event, or -1.
func oldest(vs []Version, value *string, by int) int {
	for i, v := range vs {
		if v.Step <= by && eq(v.Value, value) {
			return i
		}
	}
	return -1
}

func validValues(h History) []Violation {
	var out []Violation
	for _, r := range h.Reads {
		vs := h.Versions[r.Object]
		if newest(vs, r.Value, r.End) >= 0 {
			continue
		}
		reason := "no request ever wrote this value"
		writer := false
		for _, w := range h.Writes {
			if w.Object == r.Object && eq(w.Value, r.Value) {
				writer = true
				if later := newest(vs, r.Value, 1<<30); later >= 0 {
					reason = fmt.Sprintf("request %s committed it only later, at event %d", w.Request, vs[later].Step)
				} else {
					reason = fmt.Sprintf("request %s tried to write it but it was never committed", w.Request)
				}
			}
		}
		if h.Incomplete && writer {
			continue
		}
		out = append(out, Violation{Rule: scenario.ValidValues, Object: r.Object, Request: r.Request, Step: r.End, Value: r.Value,
			Reason: fmt.Sprintf("request %s read %s by event %d, but %s", r.Request, Show(r.Value), r.End, reason)})
	}
	return out
}

func readYourWrites(h History) []Violation {
	var out []Violation
	for _, r := range h.Reads {
		vs := h.Versions[r.Object]
		got := newest(vs, r.Value, r.End)
		if got < 0 {
			continue // not a committed value at all: that is valid_values' business
		}
		for _, w := range h.Writes {
			if w.Client != r.Client || w.Object != r.Object || !w.Acked || w.End >= r.Start {
				continue
			}
			mine := newest(vs, w.Value, w.End)
			if mine < 0 || vs[mine].Step < w.Start || got >= mine {
				continue
			}
			out = append(out, Violation{Rule: scenario.ReadYourWrites, Object: r.Object, Request: r.Request, Step: r.End, Value: r.Value,
				Reason: fmt.Sprintf("client %s wrote %s in %s (acknowledged at event %d), then %s started at event %d and read the older %s",
					r.Client, Show(w.Value), w.Request, w.End, r.Request, r.Start, Show(r.Value))})
			break
		}
	}
	return out
}

func monotonicReads(h History) []Violation {
	var out []Violation
	for _, r2 := range h.Reads {
		vs := h.Versions[r2.Object]
		got := newest(vs, r2.Value, r2.End)
		if got < 0 {
			continue
		}
		for _, r1 := range h.Reads {
			if r1.Client != r2.Client || r1.Object != r2.Object || r1.End >= r2.Start {
				continue
			}
			before := oldest(vs, r1.Value, r1.End)
			if before < 0 || got >= before {
				continue
			}
			out = append(out, Violation{Rule: scenario.MonotonicReads, Object: r2.Object, Request: r2.Request, Step: r2.End, Value: r2.Value,
				Reason: fmt.Sprintf("client %s read %s in %s (finished at event %d), then read the older %s in %s (started at event %d)",
					r2.Client, Show(r1.Value), r1.Request, r1.End, Show(r2.Value), r2.Request, r2.Start)})
			break
		}
	}
	return out
}

func boundedStaleness(h History, limit int) []Violation {
	var out []Violation
	for _, r := range h.Reads {
		vs := h.Versions[r.Object]
		i := newest(vs, r.Value, r.End)
		if i < 0 || i+1 >= len(vs) {
			continue
		}
		replaced := vs[i+1].Step
		if replaced >= r.Start-limit {
			continue
		}
		out = append(out, Violation{Rule: scenario.BoundedStaleness, Object: r.Object, Request: r.Request, Step: r.End, Value: r.Value,
			Reason: fmt.Sprintf("request %s started at event %d and read %s, which was replaced at event %d: %d events old, the limit is %d",
				r.Request, r.Start, Show(r.Value), replaced, r.Start-replaced, limit)})
	}
	return out
}
