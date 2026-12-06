// worker is the demo workload: it pops jobs off a Redis list, "works" for
// the job's duration, and records completion. On SIGTERM it finishes the job
// it holds, then exits, which is what makes scale-down lossless.
//
// Jobs are JSON: {"id": "...", "ms": 1500}. Completed IDs go to <key>:done.
package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
)

type job struct {
	ID string `json:"id"`
	MS int    `json:"ms"`
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	opt, err := redis.ParseURL(env("REDIS_URL", "redis://localhost:6379/0"))
	if err != nil {
		log.Error("bad REDIS_URL", "err", err)
		os.Exit(1)
	}
	rdb := redis.NewClient(opt)
	key := env("QUEUE_KEY", "jobs")
	host, _ := os.Hostname()

	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	// Redis calls use their own context so an in-flight job's completion is
	// recorded even after SIGTERM.
	ctx := context.Background()
	log.Info("worker started", "host", host, "queue", key)

	for stop.Err() == nil {
		res, err := rdb.BRPop(ctx, time.Second, key).Result()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			log.Error("pop", "err", err)
			time.Sleep(time.Second)
			continue
		}
		var j job
		if err := json.Unmarshal([]byte(res[1]), &j); err != nil {
			log.Error("bad job, dropping", "raw", res[1])
			continue
		}
		time.Sleep(time.Duration(j.MS) * time.Millisecond) // the "work"
		if err := rdb.RPush(ctx, key+":done", j.ID+" "+host).Err(); err != nil {
			log.Error("record done", "id", j.ID, "err", err)
		}
	}
	log.Info("SIGTERM: finished in-flight job, exiting", "host", host)
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
