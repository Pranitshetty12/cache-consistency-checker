package corpus

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
)

// Development apps. The search may be tuned on these.
func init() {
	register(Spec{Name: "stale_fill", Title: "Stale fill after invalidate", Build: staleFill})
	register(Spec{Name: "delete_before_commit", Title: "Delete before commit", Build: deleteBeforeCommit})
	register(Spec{Name: "crash_invalidation", Title: "Invalidation lost in a crash", Build: crashInvalidation})
	register(Spec{Name: "partial_multi_key", Title: "Partial multi-key invalidation", Build: partialMultiKey})
	register(Spec{Name: "write_through_overwrite", Title: "Write-through overwrite", Build: writeThroughOverwrite})
	register(Spec{Name: "expired_lock", Title: "Expired lock", Build: expiredLock})
	register(Spec{Name: "negative_caching", Title: "Negative caching", Build: negativeCaching})
	register(Spec{Name: "delayed_double_delete", Title: "Delayed double delete", Build: delayedDoubleDelete})
}

// A reader misses, reads the old row, and fills the cache after a writer has updated the row
// and deleted the key.
func staleFill(a *App) error {
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		load := func() (string, error) { return a.selectValue(in.ctx, in.id) }
		var v string
		var err error
		if a.Fixed {
			v, err = a.guardedRead(in.ctx, key(in.id), genKey(in.id), load)
		} else {
			v, err = a.plainRead(in.ctx, key(in.id), load)
		}
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		if _, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			return http.StatusOK, ok, a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id))
		}
		return http.StatusOK, ok, a.RDB.Del(in.ctx, key(in.id)).Err()
	})
	return nil
}

// The writer deletes the key inside its transaction. A reader can refill the key with the old
// row before the commit. Reads are guarded, so only the order of delete and commit is wrong.
func deleteBeforeCommit(a *App) error {
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		v, err := a.guardedRead(in.ctx, key(in.id), genKey(in.id), func() (string, error) { return a.selectValue(in.ctx, in.id) })
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		drop := func() error { return a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id)) }
		err := a.inTx(in.ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
				return err
			}
			if a.Fixed {
				return nil
			}
			return drop()
		})
		if err == nil && a.Fixed {
			err = drop()
		}
		return http.StatusOK, ok, err
	})
	return nil
}

// The app dies between the commit and the delete. The fixed version records the pending
// invalidation in the same transaction and finishes it at start-up.
func crashInvalidation(a *App) error {
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		v, err := a.guardedRead(in.ctx, key(in.id), genKey(in.id), func() (string, error) { return a.selectValue(in.ctx, in.id) })
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		if !a.Fixed {
			if _, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
				return 0, nil, err
			}
			return http.StatusOK, ok, a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id))
		}
		err := a.inTx(in.ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
				return err
			}
			_, err := tx.Exec(in.ctx, "insert into outbox (item_id) values ($1)", in.id)
			return err
		})
		if err != nil {
			return 0, nil, err
		}
		if err := a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id)); err != nil {
			return 0, nil, err
		}
		_, err = a.DB.Exec(in.ctx, "delete from outbox where item_id=$1", in.id)
		return http.StatusOK, ok, err
	})
	if !a.Fixed {
		return nil
	}
	ctx := context.Background()
	rows, err := a.DB.Query(ctx, "select item_id from outbox order by item_id")
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := a.invalidate(ctx, []string{genKey(int(id))}, key(int(id))); err != nil {
			return err
		}
		if _, err := a.DB.Exec(ctx, "delete from outbox where item_id=$1", id); err != nil {
			return err
		}
	}
	return nil
}

// One write affects two cached keys. The buggy version deletes both but protects only one
// against a late fill.
func partialMultiKey(a *App) error {
	const listKey, listGen = "list:all", "gen:list"
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		v, err := a.guardedRead(in.ctx, key(in.id), genKey(in.id), func() (string, error) { return a.selectValue(in.ctx, in.id) })
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("GET /list", func(in input) (int, any, error) {
		v, err := a.guardedRead(in.ctx, listKey, listGen, func() (string, error) {
			var v string
			err := a.DB.QueryRow(in.ctx, "select string_agg(value, ',' order by id) from items").Scan(&v)
			return v, err
		})
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		if _, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
			return 0, nil, err
		}
		gens := []string{genKey(in.id)}
		if a.Fixed {
			gens = append(gens, listGen)
		}
		return http.StatusOK, ok, a.invalidate(in.ctx, gens, key(in.id), listKey)
	})
	return nil
}

// Two writers update the row in one order and the cache in the other.
func writeThroughOverwrite(a *App) error {
	a.handle("GET /items/{id}", a.versionedRead)
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		v, err := a.updateVersioned(in)
		if err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			return http.StatusOK, ok, a.setNewer(in.ctx, key(in.id), v)
		}
		return http.StatusOK, ok, a.setPlain(in.ctx, key(in.id), v)
	})
	return nil
}

// Readers and writers exclude each other with a lock that can expire while its holder still
// works. The fixed version also guards the fill, so an expired lock does no harm.
func expiredLock(a *App) error {
	const unlock = `if redis.call('GET', KEYS[1]) == ARGV[1] then return redis.call('DEL', KEYS[1]) end return 0`
	lockKey := func(id int) string { return "lock:" + key(id) }
	lock := func(in input) (bool, error) {
		err := a.RDB.SetArgs(in.ctx, lockKey(in.id), in.req, redis.SetArgs{Mode: "NX", TTL: 5 * time.Second}).Err()
		if errors.Is(err, redis.Nil) {
			return false, nil
		}
		return err == nil, err
	}
	release := func(in input) error {
		if a.Fixed {
			return a.RDB.Eval(in.ctx, unlock, []string{lockKey(in.id)}, in.req).Err()
		}
		return a.RDB.Del(in.ctx, lockKey(in.id)).Err()
	}
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		if v, found, err := a.cached(in.ctx, key(in.id)); err != nil {
			return 0, nil, err
		} else if found {
			return value(v)
		}
		g := ""
		var err error
		if a.Fixed {
			if g, err = a.gen(in.ctx, genKey(in.id)); err != nil {
				return 0, nil, err
			}
		}
		got, err := lock(in)
		if err != nil {
			return 0, nil, err
		}
		v, err := a.selectValue(in.ctx, in.id)
		if err != nil {
			return 0, nil, err
		}
		if !got {
			return value(v) // someone else is filling the cache
		}
		if a.Fixed {
			err = a.guardedFill(in.ctx, key(in.id), genKey(in.id), g, v)
		} else {
			err = a.RDB.Set(in.ctx, key(in.id), v, 0).Err()
		}
		if err != nil {
			return 0, nil, err
		}
		if err := release(in); err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		got, err := lock(in)
		if err != nil {
			return 0, nil, err
		}
		if !got {
			return http.StatusConflict, M{"error": "busy"}, nil
		}
		if _, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			err = a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id))
		} else {
			err = a.RDB.Del(in.ctx, key(in.id)).Err()
		}
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, ok, release(in)
	})
	return nil
}

// The absence of a row is cached. A reader can store "absent" after the row was created.
func negativeCaching(a *App) error {
	const none = "__none__"
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		load := func() (string, error) {
			v, err := a.selectValue(in.ctx, in.id)
			if errors.Is(err, pgx.ErrNoRows) {
				return none, nil
			}
			return v, err
		}
		var v string
		var err error
		if a.Fixed {
			v, err = a.guardedRead(in.ctx, key(in.id), genKey(in.id), load)
		} else {
			v, err = a.plainRead(in.ctx, key(in.id), load)
		}
		if err != nil {
			return 0, nil, err
		}
		if v == none {
			return http.StatusNotFound, M{"error": "not found"}, nil
		}
		return value(v)
	})
	a.handle("POST /items/{id}", func(in input) (int, any, error) {
		if _, err := a.DB.Exec(in.ctx, "insert into items (id, value) values ($1, $2)", in.id, in.value); err != nil {
			return 0, nil, err
		}
		if a.Fixed {
			return http.StatusCreated, ok, a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id))
		}
		return http.StatusCreated, ok, a.RDB.Del(in.ctx, key(in.id)).Err()
	})
	return nil
}

// The writer deletes the key before and, through a later job, after the update. A slow reader
// can still fill the cache after the second delete.
func delayedDoubleDelete(a *App) error {
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		load := func() (string, error) { return a.selectValue(in.ctx, in.id) }
		var v string
		var err error
		if a.Fixed {
			v, err = a.guardedRead(in.ctx, key(in.id), genKey(in.id), load)
		} else {
			v, err = a.plainRead(in.ctx, key(in.id), load)
		}
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	drop := func(in input) error {
		if a.Fixed {
			return a.invalidate(in.ctx, []string{genKey(in.id)}, key(in.id))
		}
		return a.RDB.Del(in.ctx, key(in.id)).Err()
	}
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		if err := drop(in); err != nil {
			return 0, nil, err
		}
		_, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value)
		return http.StatusOK, ok, err
	})
	a.handle("POST /jobs/second-delete/{id}", func(in input) (int, any, error) {
		return http.StatusOK, ok, drop(in)
	})
	return nil
}
