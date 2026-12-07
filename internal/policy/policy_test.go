package policy

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func cfg() Config {
	return Config{
		JobsPerWorker: 10, BaseWorkers: 1, MaxBurst: 5,
		UpCooldown: 30 * time.Second, DownCooldown: 30 * time.Second, DownStable: time.Minute,
		MaxLifetime:   6 * time.Hour,
		BillingPeriod: time.Hour, RemoveWindow: 5 * time.Minute,
		PricePerPeriod: 0.01, MonthlyBudget: 10,
	}
}

func servers(ages ...time.Duration) []Server {
	var out []Server
	for i, a := range ages {
		out = append(out, Server{ID: string(rune('a' + i)), CreatedAt: t0.Add(-a)})
	}
	return out
}

func TestScaleUpToDemandCappedAtMax(t *testing.T) {
	d := Decide(cfg(), Input{Now: t0, Depth: 35})
	if d.Desired != 3 || d.Create != 3 {
		t.Fatalf("35 jobs, 10/worker, 1 base: want 3 burst, got %+v", d)
	}
	d = Decide(cfg(), Input{Now: t0, Depth: 1000})
	if d.Desired != 5 || d.Create != 5 {
		t.Fatalf("want capped at 5, got %+v", d)
	}
}

func TestNoBurstWhenBaseCopes(t *testing.T) {
	d := Decide(cfg(), Input{Now: t0, Depth: 10})
	if d.Create != 0 || d.Desired != 0 {
		t.Fatalf("base worker handles 10 jobs, got %+v", d)
	}
}

func TestUpCooldown(t *testing.T) {
	d := Decide(cfg(), Input{Now: t0, Depth: 100, Servers: servers(time.Minute), LastUp: t0.Add(-10 * time.Second)})
	if d.Create != 0 || !strings.Contains(d.Reason, "up cooldown") {
		t.Fatalf("want cooldown, got %+v", d)
	}
}

func TestBudgetLimitsCreates(t *testing.T) {
	c := cfg()
	c.MonthlyBudget = 0.025 // room for 2 more periods at 0.01
	d := Decide(c, Input{Now: t0, Depth: 1000, SpentThisMonth: 0.005})
	if d.Create != 2 || !strings.Contains(d.Reason, "budget allows") {
		t.Fatalf("want 2 within budget, got %+v", d)
	}
	d = Decide(c, Input{Now: t0, Depth: 1000, SpentThisMonth: 0.025})
	if d.Create != 0 || !strings.Contains(d.Reason, "budget exhausted") {
		t.Fatalf("want none, got %+v", d)
	}
}

func TestScaleDownWaitsForStableLowDemand(t *testing.T) {
	in := Input{Now: t0, Depth: 0, Servers: servers(58 * time.Minute)}
	d := Decide(cfg(), in)
	if len(d.Remove) != 0 || d.LowSince != t0 {
		t.Fatalf("first low tick should only start the clock, got %+v", d)
	}
	in.Now, in.LowSince = t0.Add(30*time.Second), d.LowSince
	in.Servers = servers(58*time.Minute + 30*time.Second)
	if d := Decide(cfg(), in); len(d.Remove) != 0 {
		t.Fatalf("still within DownStable, got %+v", d)
	}
	in.Now = t0.Add(61 * time.Second)
	in.Servers = []Server{{ID: "a", CreatedAt: t0.Add(-58 * time.Minute)}}
	if d := Decide(cfg(), in); len(d.Remove) != 1 {
		t.Fatalf("stable low and near period end: want removal, got %+v", d)
	}
}

func TestDemandReturningResetsLowClock(t *testing.T) {
	d := Decide(cfg(), Input{Now: t0, Depth: 30, Servers: servers(time.Minute, time.Minute), LowSince: t0.Add(-time.Hour)})
	if !d.LowSince.IsZero() {
		t.Fatalf("demand matches capacity, low clock should reset: %+v", d)
	}
}

func TestHoldsIdleServersUntilPaidPeriodEnds(t *testing.T) {
	// 10 minutes into a paid hour: removing it now saves nothing.
	in := Input{Now: t0, Depth: 0, Servers: servers(10 * time.Minute), LowSince: t0.Add(-time.Hour)}
	d := Decide(cfg(), in)
	if len(d.Remove) != 0 || !strings.Contains(d.Reason, "holding 1 idle") {
		t.Fatalf("want hold, got %+v", d)
	}
}

func TestRemovesThoseClosestToPeriodEndFirst(t *testing.T) {
	// excess 2 of 3; b (57m) and c (59m) are within the 5m window, a (20m) isn't.
	in := Input{Now: t0, Depth: 15, Servers: servers(20*time.Minute, 57*time.Minute, 59*time.Minute), LowSince: t0.Add(-time.Hour)}
	d := Decide(cfg(), in)
	if len(d.Remove) != 2 || d.Remove[0] != "c" || d.Remove[1] != "b" {
		t.Fatalf("want [c b], got %+v", d)
	}
}

func TestReapsPastMaxLifetimeEvenWhenBusy(t *testing.T) {
	d := Decide(cfg(), Input{Now: t0, Depth: 1000, Servers: servers(7*time.Hour, time.Minute)})
	if len(d.Reap) != 1 || d.Reap[0] != "a" {
		t.Fatalf("want a reaped, got %+v", d)
	}
	// The reaped server no longer counts, so demand creates a replacement.
	if d.Create != 4 {
		t.Fatalf("want 4 creates (5 desired - 1 live), got %+v", d)
	}
}

func TestCostChargesEveryStartedPeriod(t *testing.T) {
	c := cfg()
	if got := c.Cost(t0, t0.Add(time.Minute)); got != 0.01 {
		t.Fatalf("1 minute = 1 period, got %v", got)
	}
	if got := c.Cost(t0, t0.Add(61*time.Minute)); got != 0.02 {
		t.Fatalf("61 minutes = 2 periods, got %v", got)
	}
}

func TestValidate(t *testing.T) {
	if err := cfg().Validate(); err != nil {
		t.Fatal(err)
	}
	c := cfg()
	c.MaxLifetime = 0
	if err := c.Validate(); err == nil {
		t.Fatal("max_lifetime 0 must be rejected")
	}
}

func drainCfg() Config {
	c := cfg()
	c.JobsPerWorker = 0
	c.TargetDrain = 2 * time.Minute
	c.JobSeconds = 1.5
	return c
}

func TestDrainTimeUsesMeasuredJobTime(t *testing.T) {
	// 100 jobs × 15s = 1500 worker-seconds; clear in 120s → 13 workers.
	d := Decide(drainCfg(), Input{Now: t0, Depth: 100, JobSeconds: 15})
	if d.Desired != 5 || !strings.Contains(d.Reason, "15.0s/job (measured)") {
		t.Fatalf("want 13 workers → 12 burst capped at 5, got %+v", d)
	}
	// Same queue of 1.5s jobs: 150 worker-seconds → 2 workers → 1 burst.
	d = Decide(drainCfg(), Input{Now: t0, Depth: 100, JobSeconds: 1.5})
	if d.Desired != 1 {
		t.Fatalf("want 1 burst for short jobs, got %+v", d)
	}
}

func TestDrainTimeFallsBackToConfiguredJobTime(t *testing.T) {
	d := Decide(drainCfg(), Input{Now: t0, Depth: 400})
	// 400 × 1.5s = 600s / 120s = 5 workers → 4 burst.
	if d.Desired != 4 || !strings.Contains(d.Reason, "(configured)") {
		t.Fatalf("got %+v", d)
	}
}

func TestLongJobsKeepCapacityLonger(t *testing.T) {
	// The 15s-job e2e case: with jobs-per-worker, 60 queued jobs looked like
	// 3 workers' worth and burst servers were removed. By drain time it is
	// 60 × 15 / 120 = 8 workers: keep all 5.
	in := Input{Now: t0, Depth: 60, JobSeconds: 15, Servers: servers(58*time.Minute, 58*time.Minute, 58*time.Minute, 58*time.Minute, 58*time.Minute), LowSince: t0.Add(-time.Hour)}
	if d := Decide(drainCfg(), in); len(d.Remove) != 0 {
		t.Fatalf("drain-time policy should keep capacity, got %+v", d)
	}
	c := cfg()
	c.JobsPerWorker = 20
	if d := Decide(c, in); len(d.Remove) == 0 {
		t.Fatalf("jobs-per-worker policy removes here (the old behaviour), got %+v", d)
	}
}

func TestValidateDrainNeedsJobSeconds(t *testing.T) {
	c := drainCfg()
	c.JobSeconds = 0
	if err := c.Validate(); err == nil {
		t.Fatal("target_drain without job_seconds must be rejected")
	}
}
