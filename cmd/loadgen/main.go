// loadgen pushes a burst of demo jobs, then reports how many completed,
// how long it took and which hosts did the work.
//
//	loadgen -redis redis://primary:6379/0 -jobs 400 -ms 1500
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

func main() {
	url := flag.String("redis", "redis://localhost:6379/0", "Redis URL")
	key := flag.String("key", "jobs", "queue key")
	n := flag.Int("jobs", 400, "jobs to push")
	ms := flag.Int("ms", 1500, "work per job, in ms")
	wait := flag.Duration("wait", 30*time.Minute, "how long to wait for completion")
	flag.Parse()

	opt, err := redis.ParseURL(*url)
	if err != nil {
		fail(err)
	}
	rdb := redis.NewClient(opt)
	ctx := context.Background()
	run := time.Now().Format("150405")
	// Fresh completion list and job-time average for this run.
	if err := rdb.Del(ctx, *key+":done", *key+":avg_ms").Err(); err != nil {
		fail(err)
	}

	start := time.Now()
	pipe := rdb.Pipeline()
	for i := range *n {
		b, _ := json.Marshal(map[string]any{"id": fmt.Sprintf("%s-%d", run, i), "ms": *ms})
		pipe.LPush(ctx, *key, b)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		fail(err)
	}
	fmt.Printf("pushed %d jobs of %dms (%.0f worker-seconds)\n", *n, *ms, float64(*n**ms)/1000)

	for time.Since(start) < *wait {
		done, _ := rdb.LLen(ctx, *key+":done").Result()
		left, _ := rdb.LLen(ctx, *key).Result()
		fmt.Printf("%6.0fs  queued %4d  done %4d/%d\n", time.Since(start).Seconds(), left, done, *n)
		if int(done) >= *n {
			break
		}
		time.Sleep(5 * time.Second)
	}

	entries, _ := rdb.LRange(ctx, *key+":done", 0, -1).Result()
	seen := map[string]bool{}
	hosts := map[string]int{}
	dupes := 0
	for _, e := range entries {
		id, host, _ := strings.Cut(e, " ")
		if seen[id] {
			dupes++
		}
		seen[id] = true
		hosts[host]++
	}
	fmt.Printf("\ncompleted %d/%d unique (%d duplicates) in %s\n", len(seen), *n, dupes, time.Since(start).Round(time.Second))
	names := make([]string, 0, len(hosts))
	for h := range hosts {
		names = append(names, h)
	}
	sort.Strings(names)
	for _, h := range names {
		fmt.Printf("  %-28s %d jobs\n", h, hosts[h])
	}
	if len(seen) < *n {
		fmt.Printf("LOST: %d jobs never completed\n", *n-len(seen))
		os.Exit(2)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
