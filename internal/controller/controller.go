// Package controller runs the reconcile loop: observe, decide, act.
//
// The provider is the source of truth for what exists. Anything with the
// owned prefix that the controller doesn't know about (a crash mid-burst, a
// failed create that still started a server) is adopted, costed and, if it
// can't be joined, deleted.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/erenaspire7/simple-scaler/internal/deploy"
	"github.com/erenaspire7/simple-scaler/internal/ledger"
	"github.com/erenaspire7/simple-scaler/internal/policy"
	"github.com/erenaspire7/simple-scaler/internal/provider"
	"github.com/erenaspire7/simple-scaler/internal/queue"
)

type Controller struct {
	Provider provider.Provider
	Queue    queue.Queue
	Deployer deploy.Deployer
	Ledger   *ledger.Ledger
	Policy   policy.Config
	Prefix   string
	Now      func() time.Time
	Log      *slog.Logger

	JoinTimeout  time.Duration // create + join budget per scale-up
	DrainTimeout time.Duration // per server; delete proceeds after it

	lastUp, lastDown, lowSince time.Time
	joined                     map[string]bool // IDs that are serving
	lastReason                 string
	seq                        int
}

func (c *Controller) init() {
	if c.joined == nil {
		c.joined = map[string]bool{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Run ticks until ctx is cancelled. A failing tick is logged, not fatal:
// the next tick re-observes from scratch.
func (c *Controller) Run(ctx context.Context, every time.Duration) {
	c.init()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := c.Tick(ctx); err != nil && ctx.Err() == nil {
			c.Log.Error("tick failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (c *Controller) Tick(ctx context.Context) error {
	c.init()
	servers, err := c.Provider.List(ctx)
	if err != nil {
		return fmt.Errorf("list servers: %w", err)
	}
	byID := map[string]provider.Server{}
	var adopt []provider.Server
	for _, s := range servers {
		byID[s.ID] = s
		if err := c.Ledger.Created(s.ID, s.IP, s.CreatedAt); err != nil {
			return fmt.Errorf("ledger: %w", err)
		}
		if !c.joined[s.ID] {
			adopt = append(adopt, s)
		}
	}
	for id := range c.joined {
		if _, ok := byID[id]; !ok {
			// Gone from the provider without us deleting it.
			c.Log.Warn("server disappeared", "id", id)
			delete(c.joined, id)
			_ = c.Ledger.Deleted(id, c.Now())
		}
	}
	if len(adopt) > 0 {
		c.adopt(ctx, adopt)
	}

	depth, err := c.Queue.Depth(ctx)
	if err != nil {
		return fmt.Errorf("queue depth: %w", err)
	}

	var jobSeconds float64
	if t, ok := c.Queue.(queue.Timed); ok {
		if jobSeconds, err = t.JobSeconds(ctx); err != nil {
			c.Log.Warn("job time unavailable, using configured", "err", err)
			jobSeconds = 0
		}
	}

	var live []policy.Server
	for id := range c.joined {
		live = append(live, policy.Server{ID: id, CreatedAt: byID[id].CreatedAt})
	}
	now := c.Now()
	d := policy.Decide(c.Policy, policy.Input{
		Now: now, Depth: depth, JobSeconds: jobSeconds, Servers: live,
		LastUp: c.lastUp, LastDown: c.lastDown, LowSince: c.lowSince,
		SpentThisMonth: c.Ledger.Spent(now, c.Policy.Cost),
	})
	c.lowSince = d.LowSince
	acting := d.Create > 0 || len(d.Remove) > 0 || len(d.Reap) > 0
	if acting || d.Reason != c.lastReason {
		c.Log.Info("decision", "reason", d.Reason, "depth", depth, "burst", len(live),
			"create", d.Create, "remove", len(d.Remove), "reap", len(d.Reap))
		c.lastReason = d.Reason
	}

	var errs []error
	var out []provider.Server
	why := map[string]string{}
	for _, id := range d.Reap {
		out = append(out, byID[id])
		why[id] = "max lifetime"
	}
	if len(d.Remove) > 0 {
		c.lastDown = now
		for _, id := range d.Remove {
			out = append(out, byID[id])
			why[id] = "scale down"
		}
	}
	if len(out) > 0 {
		c.removeAll(ctx, out, why)
	}
	if d.Create > 0 {
		c.lastUp = now // failures count too, so a broken provider backs off
		errs = append(errs, c.scaleUp(ctx, d.Create))
	}
	return errors.Join(errs...)
}

// adopt joins servers this run didn't create. One that can't be joined is
// deleted rather than left billing.
func (c *Controller) adopt(ctx context.Context, servers []provider.Server) {
	var ips []string
	for _, s := range servers {
		c.Log.Warn("adopting unknown server", "id", s.ID, "ip", s.IP, "age", c.Now().Sub(s.CreatedAt).Round(time.Second))
		if s.IP == "" {
			continue
		}
		ips = append(ips, s.IP)
	}
	jctx, cancel := context.WithTimeout(ctx, c.JoinTimeout)
	defer cancel()
	var err error
	if len(ips) > 0 {
		err = c.Deployer.Join(jctx, ips)
	}
	for _, s := range servers {
		if err == nil && s.IP != "" {
			c.joined[s.ID] = true
			continue
		}
		why := "join failed"
		if s.IP == "" {
			why, err = "never got an IP (did not start)", nil
		}
		c.Log.Error("could not adopt, deleting", "id", s.ID, "why", why, "err", err)
		c.destroy(ctx, s)
	}
}

func (c *Controller) scaleUp(ctx context.Context, n int) error {
	cctx, cancel := context.WithTimeout(ctx, c.JoinTimeout)
	defer cancel()
	start := c.Now()

	type result struct {
		s   provider.Server
		err error
	}
	results := make([]result, n)
	var wg sync.WaitGroup
	for i := range n {
		c.seq++
		name := fmt.Sprintf("%s%d-%d", c.Prefix, start.Unix()%1_000_000, c.seq)
		wg.Go(func() {
			s, err := c.Provider.Create(cctx, name)
			results[i] = result{s, err}
		})
	}
	wg.Wait()

	var created []provider.Server
	var errs []error
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			continue
		}
		_ = c.Ledger.Created(r.s.ID, r.s.IP, r.s.CreatedAt)
		created = append(created, r.s)
	}
	if len(created) == 0 {
		return fmt.Errorf("scale up: all %d creates failed: %w", n, errors.Join(errs...))
	}
	ips := make([]string, len(created))
	for i, s := range created {
		ips[i] = s.IP
	}
	if err := c.Deployer.Join(cctx, ips); err != nil {
		// Never leave a server half-joined: it would bill without working.
		for _, s := range created {
			c.destroy(ctx, s)
		}
		return fmt.Errorf("scale up: join failed, deleted %d new servers: %w", len(created), err)
	}
	for _, s := range created {
		c.joined[s.ID] = true
	}
	c.Log.Info("scaled up", "added", len(created), "failed", n-len(created),
		"took", c.Now().Sub(start).Round(100*time.Millisecond), "burst", len(c.joined))
	return errors.Join(errs...)
}

// removeAll drains every outgoing server in one call, so the wait is the
// longest in-flight job, not the sum of them, then deletes them in parallel.
func (c *Controller) removeAll(ctx context.Context, servers []provider.Server, why map[string]string) {
	start := c.Now()
	var ips []string
	for _, s := range servers {
		delete(c.joined, s.ID)
		if s.IP != "" {
			ips = append(ips, s.IP)
		}
	}
	if len(ips) > 0 {
		dctx, cancel := context.WithTimeout(ctx, c.DrainTimeout)
		err := c.Deployer.Drain(dctx, ips)
		cancel()
		if err != nil {
			// Delete anyway: a server we can't drain still bills.
			c.Log.Error("drain failed, deleting anyway", "ips", ips, "err", err)
		}
	}
	drained := c.Now().Sub(start)
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Go(func() { c.destroy(ctx, s) })
	}
	wg.Wait()
	for _, s := range servers {
		c.Log.Info("removed", "id", s.ID, "why", why[s.ID])
	}
	c.Log.Info("scaled down", "removed", len(servers), "drain", drained.Round(100*time.Millisecond),
		"took", c.Now().Sub(start).Round(100*time.Millisecond), "burst", len(c.joined))
}

// destroy deletes a server that is not (or no longer) in c.joined. It runs
// concurrently from removeAll, so it must not touch c.joined itself.
func (c *Controller) destroy(ctx context.Context, s provider.Server) {
	if err := c.Provider.Delete(ctx, s.ID); err != nil {
		c.Log.Error("delete failed; the next tick will retry via adoption", "id", s.ID, "err", err)
		return
	}
	if s.IP != "" {
		if err := c.Deployer.Forget(s.IP); err != nil {
			c.Log.Error("forget host", "ip", s.IP, "err", err)
		}
	}
	_ = c.Ledger.Deleted(s.ID, c.Now())
}
