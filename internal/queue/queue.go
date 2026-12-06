// Package queue reports how much work is waiting.
package queue

import (
	"context"

	"github.com/redis/go-redis/v9"
)

type Queue interface {
	Depth(ctx context.Context) (int, error)
}

// RedisList is a Redis list used as a job queue (LPUSH/BRPOP or similar).
type RedisList struct {
	Client *redis.Client
	Key    string
}

func NewRedisList(url, key string) (*RedisList, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	return &RedisList{Client: redis.NewClient(opt), Key: key}, nil
}

func (r *RedisList) Depth(ctx context.Context) (int, error) {
	n, err := r.Client.LLen(ctx, r.Key).Result()
	return int(n), err
}

// Fixed is a queue whose depth a test sets directly.
type Fixed struct{ N int }

func (f *Fixed) Depth(context.Context) (int, error) { return f.N, nil }
