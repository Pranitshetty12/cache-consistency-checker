package eval

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strings"
)

// Read parses raw records.
func Read(r io.Reader) ([]Record, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var out []Record
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, sc.Err()
}

// Wilson is the 95% Wilson score interval for k successes of n.
func Wilson(k, n int) (lo, hi float64) {
	if n == 0 {
		return 0, 1
	}
	const z = 1.959964
	p, m := float64(k)/float64(n), float64(n)
	c := p + z*z/(2*m)
	d := z * math.Sqrt(p*(1-p)/m+z*z/(4*m*m))
	return max(0, (c-d)/(1+z*z/m)), min(1, (c+d)/(1+z*z/m))
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

func num(x float64) string {
	if math.IsNaN(x) {
		return "-"
	}
	if x >= 100 || x == math.Trunc(x) {
		return fmt.Sprintf("%.0f", x)
	}
	return fmt.Sprintf("%.1f", x)
}

// spread prints "median (min to max)".
func spread(xs []float64) string {
	if len(xs) == 0 {
		return "-"
	}
	return fmt.Sprintf("%s (%s to %s)", num(median(xs)), num(slices.Min(xs)), num(slices.Max(xs)))
}

type group struct{ recs []Record }

func (g group) found() (k int) {
	for _, r := range g.recs {
		if r.Found {
			k++
		}
	}
	return
}

func (g group) rate() string {
	k, n := g.found(), 0
	for _, r := range g.recs { // a run that ended in an error is neither a hit nor a miss
		if r.Problem == "" || r.Found {
			n++
		}
	}
	lo, hi := Wilson(k, n)
	if bad := len(g.recs) - n; bad > 0 {
		return fmt.Sprintf("%d/%d (%.0f%%, CI %.0f to %.0f), %d errored", k, n, 100*float64(k)/float64(max(1, n)), 100*lo, 100*hi, bad)
	}
	return fmt.Sprintf("%d/%d (%.0f%%, CI %.0f to %.0f)", k, n, 100*float64(k)/float64(max(1, n)), 100*lo, 100*hi)
}

func (g group) values(f func(Record) (float64, bool)) (out []float64) {
	for _, r := range g.recs {
		if v, ok := f(r); ok {
			out = append(out, v)
		}
	}
	return
}

func pick(recs []Record, keep func(Record) bool) group {
	var g group
	for _, r := range recs {
		if r.Kind == "search" && keep(r) {
			g.recs = append(g.recs, r)
		}
	}
	return g
}

func firstRun(r Record) (float64, bool) { return float64(r.FirstRun), r.Found }
func firstMS(r Record) (float64, bool)  { return r.FirstMS, r.Found }

// Tables renders every table from raw records. Anything without data says so.
func Tables(recs []Record) string {
	var b strings.Builder
	p := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	for _, set := range []string{"dev", "heldout"} {
		title := "Development apps (seen during development)"
		if set == "heldout" {
			title = "Held-out apps (never run before the evaluation)"
		}
		p("## %s\n", title)
		all := pick(recs, func(r Record) bool { return r.Set == set })
		if len(all.recs) == 0 {
			p("Not measured yet.\n")
			continue
		}
		apps := map[string]bool{}
		for _, r := range all.recs {
			apps[r.App] = true
		}
		var names []string
		for a := range apps {
			names = append(names, a)
		}
		sort.Strings(names)
		for _, budget := range []string{"runs", "time"} {
			p("### Equal %s budget: summary\n", map[string]string{"runs": "run-count", "time": "time"}[budget])
			p("| Strategy | Apps found in every repetition | Apps found at least once | Repetitions that found the bug | Runs to first bug | Time to first bug (ms) | False reports on fixed versions |")
			p("|---|---|---|---|---|---|---|")
			for _, s := range Strategies {
				every, once := 0, 0
				for _, a := range names {
					g := pick(all.recs, func(r Record) bool {
						return r.App == a && r.Strategy == s && r.Budget == budget && r.Variant == "buggy"
					})
					if k := g.found(); k > 0 {
						once++
						if k == len(g.recs) {
							every++
						}
					}
				}
				buggy := pick(all.recs, func(r Record) bool { return r.Strategy == s && r.Budget == budget && r.Variant == "buggy" })
				fixed := pick(all.recs, func(r Record) bool { return r.Strategy == s && r.Budget == budget && r.Variant == "fixed" })
				p("| %s | %d of %d | %d of %d | %s | %s | %s | %s |", s, every, len(names), once, len(names), buggy.rate(),
					spread(buggy.values(firstRun)), spread(buggy.values(firstMS)), fixed.rate())
			}
			p("\nRuns and time to first bug are the median (minimum to maximum) over repetitions that found the bug.\n")
			p("### Equal %s budget: repetitions that found the bug, per app\n", map[string]string{"runs": "run-count", "time": "time"}[budget])
			p("| App | %s |", strings.Join(Strategies, " | "))
			p("|---|%s", strings.Repeat("---|", len(Strategies)))
			for _, a := range names {
				row := []string{}
				for _, s := range Strategies {
					g := pick(all.recs, func(r Record) bool {
						return r.App == a && r.Strategy == s && r.Budget == budget && r.Variant == "buggy"
					})
					cell := fmt.Sprintf("%d/%d", g.found(), len(g.recs))
					if g.found() > 0 {
						cell += ", median run " + num(median(g.values(firstRun)))
					}
					row = append(row, cell)
				}
				p("| %s | %s |", a, strings.Join(row, " | "))
			}
			p("")
		}
		replayTable(p, all)
		problems := pick(all.recs, func(r Record) bool { return r.Problem != "" })
		p("### Runs that ended in an error\n")
		if len(problems.recs) == 0 {
			p("None.\n")
		} else {
			for _, r := range problems.recs {
				p("- %s %s %s seed %d (%s budget): %s", r.App, r.Variant, r.Strategy, r.Seed, r.Budget, strings.SplitN(r.Problem, "\n", 2)[0])
			}
			p("")
		}
	}
	speedTable(p, recs)
	envTable(p, recs)
	return b.String()
}

func replayTable(p func(string, ...any), all group) {
	p("### Replay and shrinking (run-count budget)\n")
	p("| Strategy | Replays that reproduced | Events before shrinking | Events after | Requests before | Requests after | Proven 1-minimal | Shrunk traces that replayed | Runs spent |")
	p("|---|---|---|---|---|---|---|---|---|")
	for _, s := range Strategies[1:] {
		g := pick(all.recs, func(r Record) bool { return r.Strategy == s && r.Budget == "runs" && r.Variant == "buggy" && r.Found })
		rep, tried, min, n, again := 0, 0, 0, 0, 0
		for _, r := range g.recs {
			rep, tried = rep+r.Replayed, tried+r.ReplayTried
			if r.Shrunk {
				n++
				again += r.ShrinkReplay
				if r.OneMinimal {
					min++
				}
			}
		}
		f := func(get func(Record) int) string {
			return spread(g.values(func(r Record) (float64, bool) { return float64(get(r)), r.Shrunk }))
		}
		p("| %s | %d of %d | %s | %s | %s | %s | %d of %d | %d of %d | %s |", s, rep, tried,
			f(func(r Record) int { return r.StepsBefore }), f(func(r Record) int { return r.StepsAfter }),
			f(func(r Record) int { return r.ReqsBefore }), f(func(r Record) int { return r.ReqsAfter }), min, n, again, n,
			f(func(r Record) int { return r.ShrinkRuns }))
	}
	p("")
}

func speedTable(p func(string, ...any), recs []Record) {
	p("## Speed, memory and proxy overhead\n")
	p("Schedules per second, from time-budget searches of fixed versions. Pruned schedules run to the end and are counted:\n")
	p("| Strategy | Median (minimum to maximum) |")
	p("|---|---|")
	for _, s := range Strategies {
		g := pick(recs, func(r Record) bool {
			return r.Strategy == s && r.Budget == "time" && r.Variant == "fixed" && r.ElapsedMS > 0 && !r.Found
		})
		p("| %s | %s |", s, spread(g.values(func(r Record) (float64, bool) { return float64(r.Runs+r.Pruned) / r.ElapsedMS * 1000, true })))
	}
	p("\nLatency of one operation, pass-through proxy against a direct connection:\n")
	p("| Operation | Direct p50 (us) | Proxy p50 (us) | Direct p99 (us) | Proxy p99 (us) | Samples each |")
	p("|---|---|---|---|---|---|")
	seen := false
	for _, r := range recs {
		if r.Kind == "overhead" {
			seen = true
			v := r.Values
			p("| %s | %s | %s | %s | %s | %.0f |", r.Name, num(v["direct_p50_us"]), num(v["proxy_p50_us"]), num(v["direct_p99_us"]), num(v["proxy_p99_us"]), v["ops"])
		}
	}
	if !seen {
		p("| Not measured yet | | | | | |")
	}
	var rss []float64
	for _, r := range recs {
		if r.Kind == "memory" && r.Values["peak_rss_mb"] > 0 {
			rss = append(rss, r.Values["peak_rss_mb"])
		}
	}
	if len(rss) == 0 {
		p("\nPeak memory of the checker process: Not measured yet.\n")
	} else {
		p("\nPeak memory of the checker process (MB, one value per shard): %s.\n", spread(rss))
	}
}

func envTable(p func(string, ...any), recs []Record) {
	p("## Environment\n")
	vals := map[string]map[string]bool{}
	for _, r := range recs {
		if r.Kind == "env" {
			for k, v := range r.Env {
				if vals[k] == nil {
					vals[k] = map[string]bool{}
				}
				vals[k][strings.TrimSpace(v)] = true
			}
		}
	}
	var keys []string
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	p("| Item | Value |")
	p("|---|---|")
	for _, k := range keys {
		var vs []string
		for v := range vals[k] {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		p("| %s | %s |", k, strings.Join(vs, "; "))
	}
	p("\nSeeds are 1 to the number of repetitions.")
}
