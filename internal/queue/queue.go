// Package queue reports how much work is waiting.
package queue

import (
	"context"
	"errors"
	"strconv"

	"github.com/redis/go-redis/v9"
)

type Queue interface {
	Depth(ctx context.Context) (int, error)
}

// Timed is a queue that also knows how long a job takes on average.
// JobSeconds returns 0 when nothing has been measured yet.
type Timed interface {
	JobSeconds(ctx context.Context) (float64, error)
}

// RedisList is a Redis list used as a job queue (LPUSH/BRPOP or similar).
// If workers keep a moving average of job time in AvgKey (milliseconds, see
// cmd/worker), the controller scales on it.
type RedisList struct {
	Client *redis.Client
	Key    string
	AvgKey string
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

func (r *RedisList) JobSeconds(ctx context.Context) (float64, error) {
	if r.AvgKey == "" {
		return 0, nil
	}
	v, err := r.Client.Get(ctx, r.AvgKey).Result()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	ms, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0, err
	}
	return ms / 1000, nil
}

// Fixed is a queue whose depth a test sets directly.
type Fixed struct {
	N       int
	Seconds float64
}

func (f *Fixed) Depth(context.Context) (int, error)          { return f.N, nil }
func (f *Fixed) JobSeconds(context.Context) (float64, error) { return f.Seconds, nil }
