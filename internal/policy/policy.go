// Package policy decides how many burst servers should exist. It is pure: no
// clocks, no I/O. The controller feeds it observations and carries out the
// decision, so every rule here can be tested without servers.
package policy

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

type Config struct {
	JobsPerWorker int // queue depth one worker is expected to keep up with
	BaseWorkers   int // workers that always run (on the primary), never burst
	MaxBurst      int // hard cap on burst servers

	UpCooldown   time.Duration // minimum gap between scale-ups
	DownCooldown time.Duration // minimum gap between scale-downs
	DownStable   time.Duration // demand must stay below capacity this long first

	MaxLifetime time.Duration // reap any burst server older than this, busy or not

	BillingPeriod  time.Duration // provider bills per started period (Hetzner: 1h); 0 = per second
	RemoveWindow   time.Duration // only remove an idle server this close to its paid period ending
	PricePerPeriod float64       // cost of one server for one period
	MonthlyBudget  float64       // hard cap on burst spend per calendar month; 0 = no cap
}

func (c Config) Validate() error {
	var errs []string
	if c.JobsPerWorker <= 0 {
		errs = append(errs, "jobs_per_worker must be > 0")
	}
	if c.MaxBurst < 0 {
		errs = append(errs, "max_burst must be >= 0")
	}
	if c.MaxLifetime <= 0 {
		errs = append(errs, "max_lifetime must be > 0 (it is what stops a forgotten server billing forever)")
	}
	if c.BillingPeriod > 0 && c.RemoveWindow <= 0 {
		errs = append(errs, "remove_window must be > 0 when billing_period is set")
	}
	if c.MonthlyBudget > 0 && c.PricePerPeriod <= 0 {
		errs = append(errs, "price_per_period must be > 0 when monthly_budget is set")
	}
	if len(errs) > 0 {
		return fmt.Errorf("policy: %s", strings.Join(errs, "; "))
	}
	return nil
}

type Server struct {
	ID        string
	CreatedAt time.Time
}

type Input struct {
	Now            time.Time
	Depth          int      // jobs waiting
	Servers        []Server // live burst servers, excluding ones already draining
	LastUp         time.Time
	LastDown       time.Time
	LowSince       time.Time // when demand first fell below capacity; zero if it isn't
	SpentThisMonth float64
}

type Decision struct {
	Desired  int      // burst servers wanted, before limits
	Create   int      // servers to create now
	Remove   []string // idle servers to drain and delete
	Reap     []string // servers past MaxLifetime, removed regardless of demand
	LowSince time.Time
	Reason   string
}

func Decide(c Config, in Input) Decision {
	d := Decision{LowSince: in.LowSince}

	var live []Server
	for _, s := range in.Servers {
		if in.Now.Sub(s.CreatedAt) >= c.MaxLifetime {
			d.Reap = append(d.Reap, s.ID)
		} else {
			live = append(live, s)
		}
	}
	reap := ""
	if len(d.Reap) > 0 {
		reap = fmt.Sprintf("; reaping %d past max lifetime %s", len(d.Reap), c.MaxLifetime)
	}

	workers := int(math.Ceil(float64(in.Depth) / float64(c.JobsPerWorker)))
	d.Desired = min(max(workers-c.BaseWorkers, 0), c.MaxBurst)
	cur := len(live)
	demand := fmt.Sprintf("queue %d / %d per worker = %d workers, %d base → want %d burst (cap %d), have %d",
		in.Depth, c.JobsPerWorker, workers, c.BaseWorkers, d.Desired, c.MaxBurst, cur)

	switch {
	case d.Desired > cur:
		d.LowSince = time.Time{}
		if since := in.Now.Sub(in.LastUp); !in.LastUp.IsZero() && since < c.UpCooldown {
			d.Reason = fmt.Sprintf("%s; up cooldown %s left", demand, (c.UpCooldown - since).Round(time.Second))
			break
		}
		want := d.Desired - cur
		allowed := want
		if c.MonthlyBudget > 0 {
			// Each new server commits at least one billing period.
			allowed = max(int((c.MonthlyBudget-in.SpentThisMonth)/c.PricePerPeriod), 0)
		}
		d.Create = min(want, allowed)
		switch {
		case d.Create == 0:
			d.Reason = fmt.Sprintf("%s; budget exhausted (%.2f of %.2f spent)", demand, in.SpentThisMonth, c.MonthlyBudget)
		case d.Create < want:
			d.Reason = fmt.Sprintf("%s; creating %d, budget allows only that (%.2f of %.2f spent)", demand, d.Create, in.SpentThisMonth, c.MonthlyBudget)
		default:
			d.Reason = fmt.Sprintf("%s; creating %d", demand, d.Create)
		}

	case d.Desired < cur:
		if d.LowSince.IsZero() {
			d.LowSince = in.Now
		}
		if low := in.Now.Sub(d.LowSince); low < c.DownStable {
			d.Reason = fmt.Sprintf("%s; demand low for %s, waiting %s", demand, low.Round(time.Second), c.DownStable)
			break
		}
		if since := in.Now.Sub(in.LastDown); !in.LastDown.IsZero() && since < c.DownCooldown {
			d.Reason = fmt.Sprintf("%s; down cooldown %s left", demand, (c.DownCooldown - since).Round(time.Second))
			break
		}
		// Prefer servers whose paid period ends soonest; an idle server whose
		// period has plenty left costs nothing extra to keep.
		cands := slices.Clone(live)
		slices.SortFunc(cands, func(a, b Server) int {
			return cmp.Compare(c.untilPeriodEnd(in.Now, a), c.untilPeriodEnd(in.Now, b))
		})
		excess := cur - d.Desired
		for _, s := range cands {
			if len(d.Remove) == excess {
				break
			}
			if c.BillingPeriod == 0 || c.untilPeriodEnd(in.Now, s) <= c.RemoveWindow {
				d.Remove = append(d.Remove, s.ID)
			}
		}
		switch {
		case len(d.Remove) == 0:
			d.Reason = fmt.Sprintf("%s; holding %d idle until their paid period ends (next in %s)",
				demand, excess, c.untilPeriodEnd(in.Now, cands[0]).Round(time.Second))
		default:
			d.Reason = fmt.Sprintf("%s; removing %d", demand, len(d.Remove))
		}

	default:
		d.LowSince = time.Time{}
		d.Reason = demand + "; steady"
	}
	d.Reason += reap
	return d
}

// untilPeriodEnd is how long until the server starts another paid period.
func (c Config) untilPeriodEnd(now time.Time, s Server) time.Duration {
	if c.BillingPeriod == 0 {
		return 0
	}
	age := max(now.Sub(s.CreatedAt), 0)
	return c.BillingPeriod - age%c.BillingPeriod
}

// Cost is what a server alive from created to end costs: every started
// period is paid in full.
func (c Config) Cost(created, end time.Time) float64 {
	if c.BillingPeriod == 0 {
		return c.PricePerPeriod * end.Sub(created).Hours()
	}
	periods := int(end.Sub(created)/c.BillingPeriod) + 1
	return float64(periods) * c.PricePerPeriod
}
