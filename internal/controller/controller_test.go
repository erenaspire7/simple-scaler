package controller

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/erenaspire7/simple-scaler/internal/deploy"
	"github.com/erenaspire7/simple-scaler/internal/ledger"
	"github.com/erenaspire7/simple-scaler/internal/policy"
	"github.com/erenaspire7/simple-scaler/internal/provider"
	"github.com/erenaspire7/simple-scaler/internal/queue"
)

type rig struct {
	c   *Controller
	p   *provider.Fake
	q   *queue.Fixed
	d   *deploy.Fake
	now time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), q: &queue.Fixed{}, d: &deploy.Fake{}}
	clock := func() time.Time { return r.now }
	r.p = provider.NewFake(clock)
	l, err := ledger.Open("")
	if err != nil {
		t.Fatal(err)
	}
	r.c = &Controller{
		Provider: r.p, Queue: r.q, Deployer: r.d, Ledger: l, Prefix: "burst-", Now: clock,
		Log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		JoinTimeout: time.Minute, DrainTimeout: time.Minute,
		Policy: policy.Config{
			JobsPerWorker: 10, BaseWorkers: 1, MaxBurst: 4,
			UpCooldown: 10 * time.Second, DownCooldown: 10 * time.Second, DownStable: 20 * time.Second,
			MaxLifetime:   time.Hour,
			BillingPeriod: time.Minute, RemoveWindow: 15 * time.Second,
			PricePerPeriod: 0.01, MonthlyBudget: 1,
		},
	}
	return r
}

func (r *rig) tick(t *testing.T) {
	t.Helper()
	if err := r.c.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func TestBurstUpAndBackDown(t *testing.T) {
	r := newRig(t)
	r.q.N = 1000
	r.tick(t)
	if len(r.p.Servers) != 4 || len(r.d.Joined) != 4 {
		t.Fatalf("want 4 created and joined, got %d / %v", len(r.p.Servers), r.d.Joined)
	}

	// Queue drains. Scale-down waits for DownStable, then the paid period's
	// last 15s, then removes.
	r.q.N = 0
	for range 20 {
		r.now = r.now.Add(5 * time.Second)
		r.tick(t)
	}
	if len(r.p.Servers) != 0 {
		t.Fatalf("want all burst servers gone, %d left", len(r.p.Servers))
	}
	if len(r.d.Drained) != 4 || len(r.d.Forgot) != 4 {
		t.Fatalf("every removal must drain then forget: drained %v forgot %v", r.d.Drained, r.d.Forgot)
	}
	if len(r.d.Drains) != 1 || len(r.d.Drains[0]) != 4 {
		t.Fatalf("all 4 should drain in one parallel call, got %v", r.d.Drains)
	}
}

func TestScalesOnMeasuredJobTime(t *testing.T) {
	r := newRig(t)
	r.c.Policy.JobsPerWorker = 0
	r.c.Policy.TargetDrain = 2 * time.Minute
	r.c.Policy.JobSeconds = 1.5
	r.q.N, r.q.Seconds = 100, 15 // 1500 worker-seconds
	r.tick(t)
	if len(r.p.Servers) != 4 {
		t.Fatalf("15s jobs need max burst, got %d", len(r.p.Servers))
	}
}

func TestJoinFailureDeletesNewServers(t *testing.T) {
	r := newRig(t)
	r.q.N = 1000
	r.d.FailJoin = true
	if err := r.c.Tick(context.Background()); err == nil {
		t.Fatal("want error")
	}
	if len(r.p.Servers) != 0 {
		t.Fatalf("half-joined servers left billing: %v", r.p.Servers)
	}
}

func TestAdoptsOrphansFromAPreviousRun(t *testing.T) {
	r := newRig(t)
	// A server a crashed controller left behind.
	r.p.Servers["burst-old"] = provider.Server{ID: "burst-old", Name: "burst-old", IP: "10.9.9.9", CreatedAt: r.now.Add(-time.Minute)}
	r.q.N = 0
	r.tick(t)
	if len(r.d.Joined) != 1 || r.d.Joined[0] != "10.9.9.9" {
		t.Fatalf("orphan should be adopted (joined), got %v", r.d.Joined)
	}
	if len(r.c.Ledger.Entries) != 1 {
		t.Fatal("orphan must be costed in the ledger")
	}
}

func TestReapsPastMaxLifetime(t *testing.T) {
	r := newRig(t)
	r.q.N = 15 // demand for 1 burst server, forever
	r.tick(t)
	if len(r.p.Servers) != 1 {
		t.Fatalf("want 1, got %d", len(r.p.Servers))
	}
	var first string
	for id := range r.p.Servers {
		first = id
	}
	r.now = r.now.Add(61 * time.Minute)
	r.tick(t)
	if _, ok := r.p.Servers[first]; ok {
		t.Fatal("server past max lifetime survived")
	}
	if len(r.p.Servers) != 1 {
		t.Fatalf("demand persists, want a replacement; got %d", len(r.p.Servers))
	}
}

func TestBudgetStopsScaleUp(t *testing.T) {
	r := newRig(t)
	r.c.Policy.MonthlyBudget = 0.02 // two server-periods
	r.q.N = 1000
	r.tick(t)
	if len(r.p.Servers) != 2 {
		t.Fatalf("budget allows 2, got %d", len(r.p.Servers))
	}
	r.now = r.now.Add(time.Minute)
	r.tick(t)
	if len(r.p.Servers) != 2 {
		t.Fatalf("budget exhausted, want no more creates; got %d", len(r.p.Servers))
	}
}
