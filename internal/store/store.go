// Package store owns the Postgres database and the Redis index a check runs against. Both are
// created by the checker. It refuses to use anything it did not create.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"

	"github.com/Pranitshetty12/cache-consistency-checker/internal/scenario"
)

const (
	markerKey = "__ccc_created__"
	leaseKey  = "__ccc_lease__"
	leaseTTL  = 3 * time.Minute
)

// Value is one object's value. A nil Text means there is no such row.
type Value = *string

// State is what Redis and Postgres hold for the scenario's objects.
type State struct {
	// Cache maps Redis keys to raw values. Missing keys are absent.
	Cache map[string]string `json:"cache"`
	// DB maps object names to committed values. nil means no row.
	DB map[string]Value `json:"db"`
}

// Store is a private database plus a private Redis index.
type Store struct {
	admin  *pgx.Conn // to the server's default database
	pg     *pgx.Conn // to the private database
	rdb    *redis.Client
	lease  string
	stop   chan struct{}
	resets int

	DBName    string
	PGAddr    string
	RedisAddr string
	RedisDB   int
	ownUser   string // owns the private database; not a superuser
	appUser   string
	appPass   string

	tables   []string
	seqs     []string
	truncate bool
	opaque   bool
	scn      *scenario.Scenario
	snapSQL  string
}

func token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// Open creates a database on the Postgres server at pgURL and leases a free Redis index.
func Open(ctx context.Context, pgURL, redisAddr string) (*Store, error) {
	cfg, err := pgx.ParseConfig(pgURL)
	if err != nil {
		return nil, errors.New("bad Postgres URL") // the URL holds a password, so do not print it
	}
	admin, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	id := token(6)
	s := &Store{admin: admin, DBName: "ccc_" + id, ownUser: "ccc_own_" + id, appUser: "ccc_app_" + id, appPass: token(16), lease: token(8),
		PGAddr: fmt.Sprintf("%s:%d", cfg.Host, cfg.Port), RedisAddr: redisAddr}
	if err := s.open(ctx, cfg); err != nil {
		s.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return s, nil
}

func (s *Store) open(ctx context.Context, cfg *pgx.ConnConfig) error {
	ownPass := token(16)
	for _, q := range []string{
		fmt.Sprintf("create role %s login password '%s' nosuperuser nocreatedb nocreaterole", s.ownUser, ownPass),
		"create database " + s.DBName,
		fmt.Sprintf("alter database %s owner to %s", s.DBName, s.ownUser),
		fmt.Sprintf("create role %s login password '%s' connection limit 40", s.appUser, s.appPass),
		fmt.Sprintf("grant connect on database %s to %s", s.DBName, s.appUser),
	} {
		if _, err := s.admin.Exec(ctx, q); err != nil {
			return fmt.Errorf("postgres: creating the private database: %w", err)
		}
	}
	c := cfg.Copy()
	c.Database, c.User, c.Password = s.DBName, s.ownUser, ownPass // scenario SQL never runs as an administrator
	var err error
	if s.pg, err = pgx.ConnectConfig(ctx, c); err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	return s.openRedis(ctx)
}

// Each step checks and acts in one script, so two checkers can never hold the same index.
const (
	takeLease  = `if redis.call('EXISTS', KEYS[2]) == 1 or (redis.call('DBSIZE') > 0 and redis.call('EXISTS', KEYS[1]) == 0) then return 0 end redis.call('SET', KEYS[1], '1') redis.call('SET', KEYS[2], ARGV[1], 'PX', ARGV[2]) return 1`
	renewLease = `if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end return redis.call('PEXPIRE', KEYS[1], ARGV[2])`
	clearIndex = `if redis.call('GET', KEYS[2]) ~= ARGV[1] then return 0 end redis.call('FLUSHDB') redis.call('SET', KEYS[1], '1') redis.call('SET', KEYS[2], ARGV[1], 'PX', ARGV[2]) return 1`
)

// renew keeps the lease while the checker runs, however long one run takes.
func (s *Store) renew(c *redis.Client, stop chan struct{}) {
	t := time.NewTicker(leaseTTL / 4)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			c.Eval(context.Background(), renewLease, []string{leaseKey}, s.lease, leaseTTL.Milliseconds())
		}
	}
}

// openRedis leases the first Redis index that is empty or was created by a checker and is idle.
func (s *Store) openRedis(ctx context.Context) error {
	for db := 1; db <= 15; db++ {
		c := redis.NewClient(&redis.Options{Addr: s.RedisAddr, DB: db, PoolSize: 1, MaxRetries: -1, Protocol: 2, DisableIdentity: true})
		got, err := c.Eval(ctx, takeLease, []string{markerKey, leaseKey}, s.lease, leaseTTL.Milliseconds()).Int()
		if err != nil {
			c.Close()
			return fmt.Errorf("redis: %w", err)
		}
		if got == 0 { // holds data the checker did not create, or another checker uses it
			c.Close()
			continue
		}
		s.rdb, s.RedisDB, s.stop = c, db, make(chan struct{})
		go s.renew(c, s.stop)
		return nil
	}
	return errors.New("redis: no free index; databases 1 to 15 hold data the checker did not create or are in use")
}

// Close drops the private database and empties the Redis index.
func (s *Store) Close(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if s.rdb != nil {
		close(s.stop)
		s.rdb.Eval(ctx, `if redis.call('GET', KEYS[1]) == ARGV[1] then redis.call('FLUSHDB') end return 1`, []string{leaseKey}, s.lease)
		s.rdb.Close()
	}
	if s.pg != nil {
		s.pg.Close(ctx)
	}
	s.admin.Exec(ctx, "drop database if exists "+s.DBName+" with (force)")
	s.admin.Exec(ctx, "drop role if exists "+s.appUser)
	s.admin.Exec(ctx, "drop role if exists "+s.ownUser)
	s.admin.Close(ctx)
}

// AppURL is the Postgres URL the app uses, through the proxy at addr.
func (s *Store) AppURL(addr string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(s.appUser, s.appPass), Host: addr, Path: "/" + s.DBName, RawQuery: "sslmode=disable"}
	return u.String()
}

// Secret is the app's database password, for redaction.
func (s *Store) Secret() string { return s.appPass }

// Opaque reports whether the schema can do work the proxies cannot see, such as triggers.
func (s *Store) Opaque() bool { return s.opaque }

// Prepare creates the scenario's schema.
func (s *Store) Prepare(ctx context.Context, scn *scenario.Scenario) error {
	s.scn = scn
	if _, err := s.pg.Exec(ctx, "drop schema public cascade"); err != nil {
		return err
	}
	if _, err := s.pg.Exec(ctx, "create schema public"); err != nil {
		return err
	}
	for _, q := range scn.Schema {
		if _, err := s.pg.Exec(ctx, q); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
		u := strings.ToUpper(q)
		for _, w := range []string{"TRIGGER", "FUNCTION", "RULE", "VIEW", "REFERENCES", "PROCEDURE"} {
			s.opaque = s.opaque || strings.Contains(u, w)
		}
		s.truncate = s.truncate || strings.Contains(u, "REFERENCES")
	}
	for _, q := range []string{
		"grant usage on schema public to " + s.appUser,
		"grant select, insert, update, delete on all tables in schema public to " + s.appUser,
		"grant usage, select on all sequences in schema public to " + s.appUser,
	} {
		if _, err := s.pg.Exec(ctx, q); err != nil {
			return err
		}
	}
	var err error
	if s.tables, err = s.names(ctx, "select quote_ident(tablename) from pg_tables where schemaname='public' order by 1"); err != nil {
		return err
	}
	if s.seqs, err = s.names(ctx, "select quote_ident(sequencename) from pg_sequences where schemaname='public' order by 1"); err != nil {
		return err
	}
	s.snapSQL = SnapshotSQL(scn)
	return nil
}

// SnapshotSQL reads every object's value as text in one row.
func SnapshotSQL(scn *scenario.Scenario) string {
	var parts []string
	for _, o := range scn.Objects {
		parts = append(parts, "(("+o.SQL+")::text)")
	}
	return "select " + strings.Join(parts, ", ")
}

func (s *Store) names(ctx context.Context, q string) ([]string, error) {
	rows, err := s.pg.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Reset restores the seed data.
func (s *Store) Reset(ctx context.Context) error {
	s.resets++
	var sql []string
	if s.truncate || s.resets%200 == 0 {
		sql = append(sql, "truncate "+strings.Join(s.tables, ", ")+" restart identity cascade")
	} else {
		for _, t := range s.tables {
			sql = append(sql, "delete from "+t)
		}
		for _, q := range s.seqs {
			sql = append(sql, "select setval('"+strings.ReplaceAll(q, "'", "''")+"', 1, false)")
		}
	}
	sql = append(sql, s.scn.Seed...)
	b := &pgx.Batch{}
	for _, q := range sql {
		b.Queue(q)
	}
	if err := s.pg.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("postgres reset: %w", err)
	}
	if n, err := s.rdb.Eval(ctx, clearIndex, []string{markerKey, leaseKey}, s.lease, leaseTTL.Milliseconds()).Int(); err != nil || n != 1 {
		return fmt.Errorf("redis reset: lost the lease on index %d (%v)", s.RedisDB, err)
	}
	if len(s.scn.CacheSeed) == 0 {
		return nil
	}
	p := s.rdb.TxPipeline()
	for _, kv := range s.scn.CacheSeed {
		p.Set(ctx, kv.Key, kv.Value, 0)
	}
	if _, err := p.Exec(ctx); err != nil {
		return fmt.Errorf("redis reset: %w", err)
	}
	return nil
}

// ResetScripts forgets cached Lua scripts so every fresh app sees the same first EVALSHA reply.
func (s *Store) ResetScripts(ctx context.Context) error { return s.rdb.ScriptFlush(ctx).Err() }

// Cache reads the raw cached value of every object's key.
func (s *Store) Cache(ctx context.Context) (map[string]string, error) {
	var keys []string
	for _, o := range s.scn.Objects {
		keys = append(keys, o.Cache.Key)
	}
	vs, err := s.rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, fmt.Errorf("redis snapshot: %w", err)
	}
	out := map[string]string{}
	for i, v := range vs {
		if str, ok := v.(string); ok {
			out[keys[i]] = str
		}
	}
	return out, nil
}

// DB reads every object's committed value.
func (s *Store) DB(ctx context.Context) (map[string]Value, error) {
	vals := make([]*string, len(s.scn.Objects))
	dst := make([]any, len(vals))
	for i := range vals {
		dst[i] = &vals[i]
	}
	if err := s.pg.QueryRow(ctx, s.snapSQL).Scan(dst...); err != nil {
		return nil, fmt.Errorf("postgres snapshot: %w", err)
	}
	out := map[string]Value{}
	for i, o := range s.scn.Objects {
		out[o.Name] = vals[i]
	}
	return out, nil
}

// Decode turns a cached value into an object value.
func Decode(c scenario.Cache, raw string) Value {
	if c.Null != "" && raw == c.Null {
		return nil
	}
	if c.Format == "json" {
		return JSONField(raw, c.Field)
	}
	return &raw
}

// JSONField extracts a field as text. Text that is not such an object comes back unchanged so
// that it shows up as a mismatch instead of disappearing.
func JSONField(raw, field string) Value {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return &raw
	}
	f, ok := m[field]
	if !ok || string(f) == "null" {
		return nil
	}
	var str string
	if json.Unmarshal(f, &str) != nil {
		str = string(f)
	}
	return &str
}

// BlockedBy lists the backends that block pid.
func (s *Store) BlockedBy(ctx context.Context, pid int) ([]int32, error) {
	var out []int32
	err := s.pg.QueryRow(ctx, "select pg_blocking_pids($1)", pid).Scan(&out)
	return out, err
}

// WaitGone waits until none of the app's backends remain, or only the given pid is checked.
func (s *Store) WaitGone(ctx context.Context, pid int) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		err := s.pg.QueryRow(ctx, "select count(*) from pg_stat_activity where datname=$1 and usename=$2 and ($3=0 or pid=$3)", s.DBName, s.appUser, pid).Scan(&n)
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("postgres backends did not exit")
		}
		time.Sleep(time.Millisecond)
	}
}

// Delete removes a key, as expiry would.
func (s *Store) Delete(ctx context.Context, key string) error { return s.rdb.Del(ctx, key).Err() }

// Exists reports which of the keys are present.
func (s *Store) Exists(ctx context.Context, keys []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(keys) == 0 {
		return out, nil
	}
	p := s.rdb.Pipeline()
	cmds := make([]*redis.IntCmd, len(keys))
	for i, k := range keys {
		cmds[i] = p.Exists(ctx, k)
	}
	if _, err := p.Exec(ctx); err != nil {
		return nil, err
	}
	for i, k := range keys {
		out[k] = cmds[i].Val() == 1
	}
	return out, nil
}

// Versions reports the server versions for evaluation records.
func (s *Store) Versions(ctx context.Context) (pg, rd string) {
	s.pg.QueryRow(ctx, "show server_version").Scan(&pg)
	if info, err := s.rdb.Info(ctx, "server").Result(); err == nil {
		for _, l := range strings.Split(info, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "redis_version:"); ok {
				rd = v
			}
		}
	}
	return pg, rd
}
