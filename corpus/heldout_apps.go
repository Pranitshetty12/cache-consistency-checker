package corpus

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"
)

// Held-out apps. Nothing may run or be tuned on these before milestone M7.
func init() {
	register(Spec{Name: "rollback_write", Title: "Invalidation after rollback", HeldOut: true, Build: rollbackWrite})
	register(Spec{Name: "replica_lag", Title: "Replica lag fill", HeldOut: true, Build: replicaLag})
	register(Spec{Name: "refresh_ahead", Title: "Refresh-ahead overwrite", HeldOut: true, Build: refreshAhead})
	register(Spec{Name: "out_of_order_events", Title: "Out-of-order change events", HeldOut: true, Build: outOfOrderEvents})
}

// Writers use an optimistic version check. The buggy version updates the cache before it knows
// whether its transaction will commit, so a rolled back value can stay cached.
func rollbackWrite(a *App) error {
	a.handle("GET /items/{id}", a.versionedRead)
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		conflict := errors.New("conflict")
		v := versioned{Value: in.value}
		err := a.inTx(in.ctx, func(tx pgx.Tx) error {
			var seen int
			if err := tx.QueryRow(in.ctx, "select version from items where id=$1", in.id).Scan(&seen); err != nil {
				return err
			}
			v.Version = seen + 1
			tag, err := tx.Exec(in.ctx, "update items set value=$2, version=$3 where id=$1 and version=$4", in.id, in.value, v.Version, seen)
			if err != nil {
				return err
			}
			if !a.Fixed {
				if err := a.setPlain(in.ctx, key(in.id), v); err != nil {
					return err
				}
			}
			if tag.RowsAffected() == 0 {
				return conflict
			}
			return nil
		})
		if errors.Is(err, conflict) {
			return http.StatusConflict, M{"error": "conflict"}, nil
		}
		if err == nil && a.Fixed {
			err = a.setNewer(in.ctx, key(in.id), v)
		}
		return http.StatusOK, ok, err
	})
	return nil
}

// Reads go to a replica that is copied by a job. The replica is simulated with a second table.
// The fixed version remembers the newest version and refuses to cache an older replica row.
func replicaLag(a *App) error {
	const fillIfFresh = `local m = redis.call('GET', KEYS[2]) if m and tonumber(ARGV[1]) < tonumber(m) then return 0 end redis.call('SET', KEYS[1], ARGV[2]) return 1`
	const invalidate = `redis.call('SET', KEYS[2], ARGV[1]) return redis.call('DEL', KEYS[1])`
	minKey := func(id int) string { return "min:" + key(id) }
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		if raw, found, err := a.cached(in.ctx, key(in.id)); err != nil {
			return 0, nil, err
		} else if found {
			var v versioned
			if err := json.Unmarshal([]byte(raw), &v); err != nil {
				return 0, nil, err
			}
			return value(v.Value)
		}
		var v versioned
		if err := a.DB.QueryRow(in.ctx, "select value, version from items_replica where id=$1", in.id).Scan(&v.Value, &v.Version); err != nil {
			return 0, nil, err
		}
		var err error
		if a.Fixed {
			err = a.RDB.Eval(in.ctx, fillIfFresh, []string{key(in.id), minKey(in.id)}, v.Version, v.String()).Err()
		} else {
			err = a.setPlain(in.ctx, key(in.id), v)
		}
		if err != nil {
			return 0, nil, err
		}
		return value(v.Value)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		v, err := a.updateVersioned(in)
		if err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			return http.StatusOK, ok, a.RDB.Eval(in.ctx, invalidate, []string{key(in.id), minKey(in.id)}, v.Version).Err()
		}
		return http.StatusOK, ok, a.RDB.Del(in.ctx, key(in.id)).Err()
	})
	a.handle("POST /replicate", func(in input) (int, any, error) {
		_, err := a.DB.Exec(in.ctx, "update items_replica set value=i.value, version=i.version from items i where i.id=items_replica.id")
		return http.StatusOK, ok, err
	})
	return nil
}

// A refresh job reloads the cache before it expires and can overwrite a newer value.
func refreshAhead(a *App) error {
	set := a.setPlain
	if a.Fixed {
		set = a.setNewer
	}
	a.handle("GET /items/{id}", a.versionedRead)
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		v, err := a.updateVersioned(in)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, ok, set(in.ctx, key(in.id), v)
	})
	a.handle("POST /refresh/{id}", func(in input) (int, any, error) {
		v, err := a.selectVersioned(in.ctx, in.id)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, ok, set(in.ctx, key(in.id), v)
	})
	return nil
}

// Two consumers take change events in order but may apply them in the other order.
func outOfOrderEvents(a *App) error {
	a.handle("GET /items/{id}", a.versionedRead)
	a.handle("POST /consume", func(in input) (int, any, error) {
		var v versioned
		var id int
		err := a.DB.QueryRow(in.ctx, `update events set taken=true where id=(
			select id from events where not taken order by id limit 1 for update skip locked)
			returning item_id, value, version`).Scan(&id, &v.Value, &v.Version)
		if errors.Is(err, pgx.ErrNoRows) {
			return http.StatusOK, M{"ok": false}, nil
		}
		if err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			return http.StatusOK, ok, a.setNewer(in.ctx, key(id), v)
		}
		return http.StatusOK, ok, a.setPlain(in.ctx, key(id), v)
	})
	return nil
}
