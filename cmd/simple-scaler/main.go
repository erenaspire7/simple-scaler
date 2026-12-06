// simple-scaler bursts Kamal queue workers across extra servers when the
// queue backs up, and removes them when it drains.
//
//	simple-scaler -config scaler.yml
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/erenaspire7/simple-scaler/internal/controller"
	"github.com/erenaspire7/simple-scaler/internal/deploy"
	"github.com/erenaspire7/simple-scaler/internal/ledger"
	"github.com/erenaspire7/simple-scaler/internal/policy"
	"github.com/erenaspire7/simple-scaler/internal/provider"
	"github.com/erenaspire7/simple-scaler/internal/queue"
)

type Config struct {
	Tick         time.Duration `yaml:"tick"`
	LedgerPath   string        `yaml:"ledger"`
	JoinTimeout  time.Duration `yaml:"join_timeout"`
	DrainTimeout time.Duration `yaml:"drain_timeout"`

	Queue struct {
		RedisURL string `yaml:"redis_url"`
		Key      string `yaml:"key"`
	} `yaml:"queue"`

	Provider struct {
		Kind     string `yaml:"kind"` // "orbstack" (hetzner later)
		Prefix   string `yaml:"prefix"`
		OrbStack struct {
			Golden    string        `yaml:"golden"`
			BootDelay time.Duration `yaml:"boot_delay"`
			FailRate  float64       `yaml:"fail_rate"`
		} `yaml:"orbstack"`
	} `yaml:"provider"`

	Kamal struct {
		Dir        string `yaml:"dir"`
		ConfigFile string `yaml:"config_file"`
		HostsFile  string `yaml:"hosts_file"`
		Role       string `yaml:"role"`
		Service    string `yaml:"service"`
		Primary    string `yaml:"primary"`
		SSHKey     string `yaml:"ssh_key"`
		Image      string `yaml:"image"`
	} `yaml:"kamal"`

	Policy struct {
		JobsPerWorker  int           `yaml:"jobs_per_worker"`
		BaseWorkers    int           `yaml:"base_workers"`
		MaxBurst       int           `yaml:"max_burst"`
		UpCooldown     time.Duration `yaml:"up_cooldown"`
		DownCooldown   time.Duration `yaml:"down_cooldown"`
		DownStable     time.Duration `yaml:"down_stable"`
		MaxLifetime    time.Duration `yaml:"max_lifetime"`
		BillingPeriod  time.Duration `yaml:"billing_period"`
		RemoveWindow   time.Duration `yaml:"remove_window"`
		PricePerPeriod float64       `yaml:"price_per_period"`
		MonthlyBudget  float64       `yaml:"monthly_budget"`
	} `yaml:"policy"`
}

func main() {
	path := flag.String("config", "scaler.yml", "config file")
	once := flag.Bool("once", false, "run a single tick and exit")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(*path, *once, log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(path string, once bool, log *slog.Logger) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	pc := policy.Config(cfg.Policy)
	if err := pc.Validate(); err != nil {
		return err
	}
	if cfg.Provider.Prefix == "" {
		return fmt.Errorf("provider.prefix is required: it is how the controller knows which servers it owns")
	}

	var prov provider.Provider
	switch cfg.Provider.Kind {
	case "orbstack":
		o := cfg.Provider.OrbStack
		prov = &provider.OrbStack{Golden: o.Golden, Prefix: cfg.Provider.Prefix, BootDelay: o.BootDelay, FailRate: o.FailRate}
	default:
		return fmt.Errorf("unknown provider.kind %q", cfg.Provider.Kind)
	}

	q, err := queue.NewRedisList(cfg.Queue.RedisURL, cfg.Queue.Key)
	if err != nil {
		return err
	}
	l, err := ledger.Open(cfg.LedgerPath)
	if err != nil {
		return err
	}
	k := cfg.Kamal
	dep := &deploy.Kamal{Dir: k.Dir, ConfigFile: k.ConfigFile, HostsFile: k.HostsFile, Role: k.Role, Service: k.Service,
		Primary: k.Primary, SSHKey: k.SSHKey, Image: k.Image,
		Log: func(f string, a ...any) { log.Debug(fmt.Sprintf(f, a...)) }}

	c := &controller.Controller{
		Provider: prov, Queue: q, Deployer: dep, Ledger: l, Policy: pc,
		Prefix: cfg.Provider.Prefix, Log: log,
		JoinTimeout: cfg.JoinTimeout, DrainTimeout: cfg.DrainTimeout,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if once {
		return c.Tick(ctx)
	}
	log.Info("simple-scaler running", "tick", cfg.Tick, "max_burst", pc.MaxBurst, "provider", cfg.Provider.Kind)
	c.Run(ctx, cfg.Tick)
	log.Info("stopped; burst servers stay up and are adopted on the next start")
	return nil
}
