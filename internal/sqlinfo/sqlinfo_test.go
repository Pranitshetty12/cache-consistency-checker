package sqlinfo

import (
	"strings"
	"testing"
)

func TestAnalyze(t *testing.T) {
	for _, c := range []struct {
		sql    string
		kind   Kind
		verb   string
		reads  string
		writes string
	}{
		{"select value from items where id=$1", Read, "SELECT", "items", ""},
		{"SELECT a FROM public.items i, other o WHERE i.id=o.id;", Read, "SELECT", "items,other", ""},
		{"select sum(price) from items", Read, "SELECT", "items", ""},
		{"select * from a join b on a.x=b.x left join only c using (x)", Read, "SELECT", "a,b,c", ""},
		{"select x from (select y from inner_t where z in (1,2)) q", Read, "SELECT", "inner_t", ""},
		{"select my_func(1)", Read, "SELECT", "*", "*"},
		{"select pg_advisory_xact_lock(1)", Read, "SELECT", "*", "*"},
		{"select a from items where id=1 for update skip locked", Read, "SELECT FOR UPDATE", "items", "items"},
		{"select a from items for share", Read, "SELECT", "items", "items"},
		{"insert into items (id, value) values ($1, 'a;b')", Write, "INSERT", "items", "items"},
		{`insert into "Items" (id) select id from src`, Write, "INSERT", "Items,src", "Items"},
		{"insert into items(id) values (1) on conflict (id) do update set id=2", Write, "INSERT", "items", "items"},
		{"update items set value=$2, version=version+1 where id=$1 returning version", Write, "UPDATE", "items", "items"},
		{"update items set value=(select max(v) from t2) where id=1", Write, "UPDATE", "items,t2", "items"},
		{"delete from items where id in (select id from dead)", Write, "DELETE", "dead,items", "items"},
		{"with x as (delete from a returning 1) select * from x", Write, "WITH", "*", "*"},
		{"begin", Begin, "BEGIN", "", ""},
		{"START TRANSACTION", Begin, "BEGIN", "", ""},
		{"commit;", Commit, "COMMIT", "", ""},
		{"rollback", Rollback, "ROLLBACK", "", ""},
		{"rollback to savepoint a", Savepoint, "ROLLBACK TO", "", ""},
		{"savepoint a", Savepoint, "SAVEPOINT", "", ""},
		{"-- ping", Empty, "EMPTY", "", ""},
		{"/* a /* nested */ b */ ;", Empty, "EMPTY", "", ""},
	} {
		in := Analyze(c.sql)
		if in.Kind != c.kind || in.Verb != c.verb || strings.Join(in.Reads, ",") != c.reads || strings.Join(in.Writes, ",") != c.writes {
			t.Errorf("%q: got %+v", c.sql, in)
		}
	}
}

func TestUnsupported(t *testing.T) {
	for _, sql := range []string{
		"select 1; drop table x", "copy items from stdin", "listen x", "create table x()", "set role a", "prepare transaction 'x'",
		"commit prepared 'x'", "rollback and chain", "select 'abc", "/* open", `select "x`, "$a$ open", "truncate items",
		"select * into t2 from t1", "lock table x", "do $$ begin end $$", "call p()", "vacuum", "explain select 1",
	} {
		if in := Analyze(sql); in.Kind != Unsupported || in.Reason == "" {
			t.Errorf("%q accepted: %+v", sql, in)
		}
	}
}

func TestQuotedTextIsNotCode(t *testing.T) {
	for _, sql := range []string{
		"select 'from secret; x' from items", "select $$ ; from secret $$ from items", `select E'\'; from secret' from items`,
		"select 1 /* from secret; */ from items -- ; from secret",
	} {
		if in := Analyze(sql); in.Kind != Read || strings.Join(in.Reads, ",") != "items" {
			t.Errorf("%q: %+v", sql, in)
		}
	}
}

func TestIsolationAndNondeterminism(t *testing.T) {
	if !Analyze("begin isolation level serializable").Isolation || Analyze("begin isolation level read committed").Isolation {
		t.Error("isolation")
	}
	if Analyze("update items set at=now()").Nondet != "now" || Analyze("select a from t").Nondet != "" {
		t.Error("nondeterminism")
	}
}

func FuzzAnalyze(f *testing.F) {
	f.Add("select a from b where c = 'x'")
	f.Add("insert into t(a) values ($1)")
	f.Fuzz(func(t *testing.T, sql string) {
		in := Analyze(sql)
		if in.Kind == Write && len(in.Writes) == 0 {
			t.Fatal("a write must write something")
		}
	})
}
