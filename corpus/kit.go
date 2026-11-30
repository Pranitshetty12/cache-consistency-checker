// Package corpus holds 12 small apps. Each has a buggy and a fixed version of one known cache
// bug. The apps know nothing about the checker: they read their addresses from the environment.
package corpus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// App is what handlers use.
type App struct {
	DB    *pgxpool.Pool
	RDB   *redis.Client
	Fixed bool
	mux   *http.ServeMux
}

// Spec describes one app.
type Spec struct {
	Name    string
	Title   string
	HeldOut bool
	Build   func(*App) error // registers handlers; may also recover state at start-up
}

var specs = map[string]Spec{}

// library is the app over a real cache library. It is not part of the corpus.
var library Spec

func register(s Spec) { specs[s.Name] = s }

// All lists the apps by name.
func All() []Spec {
	var out []Spec
	for _, s := range specs {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

type input struct {
	ctx   context.Context
	id    int
	value string
	req   string // X-Request-Id, unique per request
}

// handle registers a handler that returns a status and a JSON body.
func (a *App) handle(pattern string, fn func(input) (int, any, error)) {
	a.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		in := input{ctx: r.Context(), req: r.Header.Get("X-Request-Id")}
		in.id, _ = strconv.Atoi(r.PathValue("id"))
		if r.Method != http.MethodGet && r.ContentLength > 0 {
			var b struct{ Value string }
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&b); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			in.value = b.Value
		}
		status, body, err := fn(in)
		if err != nil {
			fmt.Fprintln(os.Stderr, pattern, err)
			status, body = http.StatusInternalServerError, map[string]string{"error": "internal error"}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(body)
	})
}

// Serve runs one app until it is killed.
func Serve(name string, fixed bool) error {
	s, found := specs[name]
	if name == library.Name && name != "" {
		s, found = library, true
	}
	if !found {
		return fmt.Errorf("unknown app %q", name)
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	a := &App{DB: db, Fixed: fixed, mux: http.NewServeMux(), RDB: redis.NewClient(&redis.Options{
		Addr: os.Getenv("REDIS_ADDR"), MaxRetries: -1, ReadTimeout: time.Minute, WriteTimeout: time.Minute,
	})}
	if err := s.Build(a); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", os.Getenv("LISTEN_ADDR"))
	if err != nil {
		return err
	}
	return http.Serve(ln, a.mux)
}

func key(id int) string    { return fmt.Sprintf("item:%d", id) }
func genKey(id int) string { return fmt.Sprintf("gen:item:%d", id) }

// M is a JSON object.
type M = map[string]any

func value(v string) (int, any, error) { return http.StatusOK, M{"value": v}, nil }

var ok = M{"ok": true}

// cached reads a key. found is false on a miss.
func (a *App) cached(ctx context.Context, k string) (v string, found bool, err error) {
	v, err = a.RDB.Get(ctx, k).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	return v, err == nil, err
}

func (a *App) selectValue(ctx context.Context, id int) (string, error) {
	var v string
	err := a.DB.QueryRow(ctx, "select value from items where id=$1", id).Scan(&v)
	return v, err
}

// --- The generation guard, used by several fixed versions. Writers raise a counter when they
// invalidate. A reader remembers the counter before it reads the database and fills the cache
// only if the counter has not moved. ---

const fillIfGen = `if (redis.call('GET', KEYS[2]) or '0') == ARGV[1] then redis.call('SET', KEYS[1], ARGV[2]) return 1 end return 0`

func (a *App) gen(ctx context.Context, k string) (string, error) {
	v, found, err := a.cached(ctx, k)
	if !found {
		v = "0"
	}
	return v, err
}

func (a *App) guardedFill(ctx context.Context, k, gk, gen, v string) error {
	return a.RDB.Eval(ctx, fillIfGen, []string{k, gk}, gen, v).Err()
}

// invalidate raises the counters and deletes the keys in one transaction.
func (a *App) invalidate(ctx context.Context, gens []string, keys ...string) error {
	_, err := a.RDB.TxPipelined(ctx, func(p redis.Pipeliner) error {
		for _, g := range gens {
			p.Incr(ctx, g)
		}
		p.Del(ctx, keys...)
		return nil
	})
	return err
}

// guardedRead is a correct cache-aside read.
func (a *App) guardedRead(ctx context.Context, k, gk string, load func() (string, error)) (string, error) {
	if v, found, err := a.cached(ctx, k); err != nil || found {
		return v, err
	}
	g, err := a.gen(ctx, gk)
	if err != nil {
		return "", err
	}
	v, err := load()
	if err != nil {
		return "", err
	}
	return v, a.guardedFill(ctx, k, gk, g, v)
}

// plainRead is a cache-aside read with no guard.
func (a *App) plainRead(ctx context.Context, k string, load func() (string, error)) (string, error) {
	if v, found, err := a.cached(ctx, k); err != nil || found {
		return v, err
	}
	v, err := load()
	if err != nil {
		return "", err
	}
	return v, a.RDB.Set(ctx, k, v, 0).Err()
}

// --- Versioned values, used by the write-through apps. ---

const setIfNewer = `local c = redis.call('GET', KEYS[1]) if c and cjson.decode(c).version >= tonumber(ARGV[1]) then return 0 end redis.call('SET', KEYS[1], ARGV[2]) return 1`

type versioned struct {
	Value   string `json:"value"`
	Version int    `json:"version"`
}

func (v versioned) String() string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (a *App) setPlain(ctx context.Context, k string, v versioned) error {
	return a.RDB.Set(ctx, k, v.String(), 0).Err()
}

func (a *App) setNewer(ctx context.Context, k string, v versioned) error {
	return a.RDB.Eval(ctx, setIfNewer, []string{k}, v.Version, v.String()).Err()
}

func (a *App) selectVersioned(ctx context.Context, id int) (versioned, error) {
	var v versioned
	err := a.DB.QueryRow(ctx, "select value, version from items where id=$1", id).Scan(&v.Value, &v.Version)
	return v, err
}

// versionedRead reads a versioned value and fills the cache safely.
func (a *App) versionedRead(in input) (int, any, error) {
	raw, found, err := a.cached(in.ctx, key(in.id))
	if err != nil {
		return 0, nil, err
	}
	var v versioned
	if found {
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return 0, nil, err
		}
		return value(v.Value)
	}
	if v, err = a.selectVersioned(in.ctx, in.id); err != nil {
		return 0, nil, err
	}
	if err := a.setNewer(in.ctx, key(in.id), v); err != nil {
		return 0, nil, err
	}
	return value(v.Value)
}

func (a *App) updateVersioned(in input) (versioned, error) {
	v := versioned{Value: in.value}
	err := a.DB.QueryRow(in.ctx, "update items set value=$2, version=version+1 where id=$1 returning version", in.id, in.value).Scan(&v.Version)
	return v, err
}

// inTx runs fn in a transaction.
func (a *App) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
