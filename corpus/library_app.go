package corpus

import (
	"net/http"
	"time"

	"github.com/go-redis/cache/v9"
)

// The real library: github.com/go-redis/cache/v9, unmodified, used as its README shows. It is not
// part of the 12 corpus apps and has no "fixed" version; the variant flag is ignored.
func init() {
	library = Spec{Name: "go_redis_cache", Title: "Real library: go-redis/cache", Build: goRedisCache}
}

func goRedisCache(a *App) error {
	c := cache.New(&cache.Options{Redis: a.RDB})
	a.handle("GET /items/{id}", func(in input) (int, any, error) {
		var v string
		err := c.Once(&cache.Item{Ctx: in.ctx, Key: key(in.id), Value: &v, TTL: time.Hour,
			Do: func(*cache.Item) (any, error) { return a.selectValue(in.ctx, in.id) }})
		if err != nil {
			return 0, nil, err
		}
		return value(v)
	})
	a.handle("PUT /items/{id}", func(in input) (int, any, error) {
		if _, err := a.DB.Exec(in.ctx, "update items set value=$2 where id=$1", in.id, in.value); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, ok, c.Delete(in.ctx, key(in.id))
	})
	return nil
}
