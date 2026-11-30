// Package scenario loads scenario files. A scenario is data only: it can never name a program
// to run. The app command comes from the command line.
package scenario

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/sqlinfo"
)

// Size limits.
const (
	MaxFile     = 256 << 10
	MaxRequests = 16
	MaxObjects  = 16
	MaxSQL      = 64
	MaxText     = 16 << 10
)

// Rule names.
const (
	Converges        = "converges"
	ReadYourWrites   = "read_your_writes"
	MonotonicReads   = "monotonic_reads"
	ValidValues      = "valid_values"
	BoundedStaleness = "bounded_staleness"
)

// Scenario is one test case.
type Scenario struct {
	Version     int    `yaml:"version" json:"version"`
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description" json:"description"`
	// SharedMemory is true (the default) when requests may affect each other through memory
	// inside the app. Pruning is only sound when it is false.
	SharedMemory *bool     `yaml:"shared_memory" json:"shared_memory"`
	Schema       []string  `yaml:"schema" json:"schema"`
	Seed         []string  `yaml:"seed" json:"seed"`
	CacheSeed    []CacheKV `yaml:"cache_seed" json:"cache_seed"`
	Objects      []Object  `yaml:"objects" json:"objects"`
	Requests     []Request `yaml:"requests" json:"requests"`
	Rules        []Rule    `yaml:"rules" json:"rules"`
	Faults       Faults    `yaml:"faults" json:"faults"`
	Limits       Limits    `yaml:"limits" json:"limits"`

	// Hash identifies the file's content.
	Hash string `yaml:"-" json:"hash"`
}

// CacheKV is a key present in Redis before the requests start.
type CacheKV struct {
	Key     string `yaml:"key" json:"key"`
	Value   string `yaml:"value" json:"value"`
	Expires bool   `yaml:"expires" json:"expires"`
}

// Object is one logical value that lives in Postgres and may be cached in Redis.
type Object struct {
	Name  string `yaml:"name" json:"name"`
	SQL   string `yaml:"sql" json:"sql"`
	Cache Cache  `yaml:"cache" json:"cache"`
}

// Cache says where and how an object is cached.
type Cache struct {
	Key string `yaml:"key" json:"key"`
	// Format is raw (default) or json.
	Format string `yaml:"format" json:"format"`
	Field  string `yaml:"field" json:"field"`
	// Null is the cached text that means "no such row".
	Null string `yaml:"null" json:"null"`
}

// Request is one HTTP request to the app. Each request is one lane.
type Request struct {
	ID     string   `yaml:"id" json:"id"`
	Client string   `yaml:"client" json:"client"`
	Method string   `yaml:"method" json:"method"`
	Path   string   `yaml:"path" json:"path"`
	Body   string   `yaml:"body" json:"body"`
	After  []string `yaml:"after" json:"after"`
	Read   *Read    `yaml:"read" json:"read,omitempty"`
	Write  *Write   `yaml:"write" json:"write,omitempty"`
}

// Read says the response of a request is an observation of an object.
type Read struct {
	Object string `yaml:"object" json:"object"`
	Field  string `yaml:"field" json:"field"` // JSON field; empty means the whole body
}

// Write says a request intends to set an object. A missing value means deleting it.
type Write struct {
	Object string  `yaml:"object" json:"object"`
	Value  *string `yaml:"value" json:"value"`
}

// Rule is one consistency rule to check.
type Rule struct {
	Name      string `yaml:"name" json:"name"`
	MaxEvents int    `yaml:"max_events" json:"max_events,omitempty"`
}

// Faults says how many of each fault a schedule may contain.
type Faults struct {
	Expiry    int `yaml:"expiry" json:"expiry"`
	Crash     int `yaml:"crash" json:"crash"`
	Drop      int `yaml:"drop_connection" json:"drop_connection"`
	LateReply int `yaml:"late_reply" json:"late_reply"`
}

// Limits bound one run.
type Limits struct {
	MaxSteps int `yaml:"max_steps" json:"max_steps"`
	// BlockMS is how long a request may be silent before it counts as waiting inside the app.
	BlockMS int `yaml:"block_ms" json:"block_ms"`
	RunMS   int `yaml:"run_ms" json:"run_ms"`
}

// Shared reports whether requests may interact through app memory.
func (s *Scenario) Shared() bool { return s.SharedMemory == nil || *s.SharedMemory }

// Request finds a request by id.
func (s *Scenario) Request(id string) *Request {
	for i := range s.Requests {
		if s.Requests[i].ID == id {
			return &s.Requests[i]
		}
	}
	return nil
}

// Keep returns a copy with only the given requests. Dependencies on removed requests go away.
func (s *Scenario) Keep(ids map[string]bool) *Scenario {
	c := *s
	c.Requests = nil
	for _, r := range s.Requests {
		if !ids[r.ID] {
			continue
		}
		var after []string
		for _, a := range r.After {
			if ids[a] {
				after = append(after, a)
			}
		}
		r.After = after
		c.Requests = append(c.Requests, r)
	}
	return &c
}

// Load reads and checks a scenario file.
func Load(path string) (*Scenario, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFile+1))
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse checks a scenario.
func Parse(b []byte) (*Scenario, error) {
	if len(b) > MaxFile {
		return nil, fmt.Errorf("scenario is larger than %d bytes", MaxFile)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var s Scenario
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("scenario: %w", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return nil, errors.New("scenario: only one YAML document is allowed")
	}
	sum := sha256.Sum256(b)
	s.Hash = hex.EncodeToString(sum[:])
	if err := s.check(); err != nil {
		return nil, fmt.Errorf("scenario: %w", err)
	}
	return &s, nil
}

var nameRE = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,63}$`)

func (s *Scenario) check() error {
	if s.Version != 1 {
		return fmt.Errorf("version must be 1, got %d", s.Version)
	}
	if !nameRE.MatchString(s.Name) {
		return fmt.Errorf("bad name %q", s.Name)
	}
	if n := len(s.Schema); n == 0 || n > MaxSQL {
		return fmt.Errorf("schema must have 1 to %d statements", MaxSQL)
	}
	if len(s.Seed) > MaxSQL || len(s.CacheSeed) > MaxObjects {
		return errors.New("too many seed entries")
	}
	for _, q := range append(append([]string{}, s.Schema...), s.Seed...) {
		if len(q) > MaxText {
			return errors.New("a SQL statement is too long")
		}
	}
	objs := map[string]bool{}
	if n := len(s.Objects); n == 0 || n > MaxObjects {
		return fmt.Errorf("need 1 to %d objects", MaxObjects)
	}
	for i := range s.Objects {
		o := &s.Objects[i]
		if !nameRE.MatchString(o.Name) || objs[o.Name] {
			return fmt.Errorf("bad or repeated object name %q", o.Name)
		}
		objs[o.Name] = true
		in := sqlinfo.Analyze(o.SQL)
		if in.Kind != sqlinfo.Read || len(in.Writes) > 0 {
			return fmt.Errorf("object %q: sql must be one plain SELECT", o.Name)
		}
		o.SQL = strings.TrimRight(strings.TrimSpace(o.SQL), "; \n")
		if o.Cache.Format == "" {
			o.Cache.Format = "raw"
		}
		if o.Cache.Format != "raw" && (o.Cache.Format != "json" || o.Cache.Field == "") {
			return fmt.Errorf("object %q: cache format must be raw, or json with a field", o.Name)
		}
		if o.Cache.Key == "" || len(o.Cache.Key) > 256 {
			return fmt.Errorf("object %q: cache key must be 1 to 256 characters", o.Name)
		}
	}
	if n := len(s.Requests); n == 0 || n > MaxRequests {
		return fmt.Errorf("need 1 to %d requests", MaxRequests)
	}
	seen := map[string]bool{}
	values := map[string]bool{}
	for i := range s.Requests {
		r := &s.Requests[i]
		if !nameRE.MatchString(r.ID) || seen[r.ID] {
			return fmt.Errorf("bad or repeated request id %q", r.ID)
		}
		if r.Client == "" {
			r.Client = r.ID
		}
		switch r.Method {
		case "GET", "POST", "PUT", "DELETE", "PATCH":
		default:
			return fmt.Errorf("request %q: bad method %q", r.ID, r.Method)
		}
		if !strings.HasPrefix(r.Path, "/") || strings.HasPrefix(r.Path, "//") || len(r.Path) > 512 || strings.ContainsAny(r.Path, " \r\n\t") {
			return fmt.Errorf("request %q: bad path %q", r.ID, r.Path)
		}
		if len(r.Body) > MaxText {
			return fmt.Errorf("request %q: body too long", r.ID)
		}
		for _, a := range r.After {
			if !seen[a] {
				return fmt.Errorf("request %q: after %q must name an earlier request", r.ID, a)
			}
		}
		if r.Read != nil && !objs[r.Read.Object] {
			return fmt.Errorf("request %q reads unknown object %q", r.ID, r.Read.Object)
		}
		if w := r.Write; w != nil {
			if !objs[w.Object] {
				return fmt.Errorf("request %q writes unknown object %q", r.ID, w.Object)
			}
			k := w.Object + "\x00(deleted)"
			if w.Value != nil {
				k = w.Object + "\x00=" + *w.Value
			}
			if values[k] {
				return fmt.Errorf("request %q: each write to an object must use a different value, so reads can be matched to writes", r.ID)
			}
			values[k] = true
		}
		seen[r.ID] = true
	}
	if len(s.Rules) == 0 || len(s.Rules) > 8 {
		return errors.New("need 1 to 8 rules")
	}
	for _, r := range s.Rules {
		switch r.Name {
		case Converges, ReadYourWrites, MonotonicReads, ValidValues:
			if r.MaxEvents != 0 {
				return fmt.Errorf("rule %s does not take max_events", r.Name)
			}
		case BoundedStaleness:
			if r.MaxEvents < 0 || r.MaxEvents > 1000 {
				return errors.New("bounded_staleness: max_events must be 0 to 1000")
			}
		default:
			return fmt.Errorf("unknown rule %q", r.Name)
		}
	}
	for _, n := range []int{s.Faults.Expiry, s.Faults.Crash, s.Faults.Drop, s.Faults.LateReply} {
		if n < 0 || n > 4 {
			return errors.New("each fault count must be 0 to 4")
		}
	}
	def := func(p *int, d, lo, hi int, name string) error {
		if *p == 0 {
			*p = d
		}
		if *p < lo || *p > hi {
			return fmt.Errorf("limits.%s must be %d to %d", name, lo, hi)
		}
		return nil
	}
	return errors.Join(
		def(&s.Limits.MaxSteps, 200, 1, 1000, "max_steps"),
		def(&s.Limits.BlockMS, 1000, 10, 10000, "block_ms"),
		def(&s.Limits.RunMS, 15000, 500, 120000, "run_ms"),
	)
}
