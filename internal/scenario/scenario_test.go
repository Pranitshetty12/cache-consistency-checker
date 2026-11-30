package scenario

import (
	"strings"
	"testing"
)

const good = `
version: 1
name: demo
schema: ["create table items (id int primary key, value text)"]
seed: ["insert into items values (1, 'old')"]
objects:
  - {name: item1, sql: "select value from items where id = 1;", cache: {key: "item:1"}}
requests:
  - {id: r1, method: GET, path: /items/1, read: {object: item1, field: value}}
  - {id: w1, method: PUT, path: /items/1, body: '{"value":"new"}', write: {object: item1, value: new}, after: [r1]}
rules: [{name: converges}]
`

func TestLoadDefaults(t *testing.T) {
	s, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Shared() || s.Limits.MaxSteps != 200 || s.Requests[0].Client != "r1" || strings.HasSuffix(s.Objects[0].SQL, ";") || len(s.Hash) != 64 {
		t.Fatalf("%+v", s)
	}
	k := s.Keep(map[string]bool{"w1": true})
	if len(k.Requests) != 1 || len(k.Requests[0].After) != 0 || len(s.Requests) != 2 {
		t.Fatal("Keep must drop dependencies on removed requests and not change the original")
	}
}

func TestRejected(t *testing.T) {
	for name, edit := range map[string][2]string{
		"unknown field":     {"version: 1", "version: 1\ncommand: rm"},
		"version":           {"version: 1", "version: 2"},
		"name":              {"name: demo", "name: '../x'"},
		"object sql":        {"select value from items where id = 1;", "delete from items"},
		"object two sql":    {"where id = 1;", "where id = 1; drop table items"},
		"method":            {"method: GET", "method: FOO"},
		"absolute url":      {"path: /items/1, read", "path: 'http://evil/', read"},
		"protocol relative": {"path: /items/1, read", "path: //evil/x, read"},
		"after later":       {"id: r1, method", "id: r1, after: [w1], method"},
		"unknown object":    {"read: {object: item1", "read: {object: nope"},
		"repeated id":       {"id: w1", "id: r1"},
		"unknown rule":      {"converges", "vibes"},
		"rule argument":     {"{name: converges}", "{name: converges, max_events: 3}"},
		"no rules":          {"rules: [{name: converges}]", "rules: []"},
		"two documents":     {"rules: [", "---\nrules: ["},
		"fault budget":      {"rules: [", "faults: {crash: 99}\nrules: ["},
		"limit":             {"rules: [", "limits: {max_steps: 99999}\nrules: ["},
	} {
		in := strings.Replace(good, edit[0], edit[1], 1)
		if in == good {
			t.Fatalf("%s: edit did nothing", name)
		}
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := Parse([]byte(strings.Repeat("#", MaxFile+1))); err == nil {
		t.Error("oversized file accepted")
	}
}

func TestRepeatedWriteValuesRejected(t *testing.T) {
	in := strings.Replace(good, "rules:", "  - {id: w2, method: PUT, path: /x, write: {object: item1, value: new}}\nrules:", 1)
	if _, err := Parse([]byte(in)); err == nil || !strings.Contains(err.Error(), "different value") {
		t.Fatal(err)
	}
}
