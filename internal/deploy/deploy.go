// Package deploy joins burst servers to the app and drains them out again.
package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type Deployer interface {
	// Join deploys the running version to the given new hosts.
	Join(ctx context.Context, ips []string) error
	// Drain stops the app on the given hosts at once, giving in-flight jobs
	// time to finish.
	Drain(ctx context.Context, ips []string) error
	// Forget removes a host from the app's host list after it's deleted.
	Forget(ip string) error
}

// Kamal drives Kamal (from its Docker image, so no Ruby is needed).
//
// deploy.yml reads burst hosts from HostsFile via ERB, because Kamal only
// accepts --hosts values that are in its config. Every call is serialised:
// Kamal deploys take a lock on the primary.
type Kamal struct {
	Dir        string // directory Kamal runs in (build context, .kamal/)
	ConfigFile string // deploy.yml path relative to Dir; empty = config/deploy.yml
	HostsFile  string // file deploy.yml reads burst IPs from, one per line
	Role       string // role burst servers run, e.g. "workers"
	Service    string // Kamal service name
	Primary    string // IP of the always-on server, used to read the running version
	SSHKey     string // private key Kamal uses for root@host
	Image      string // e.g. ghcr.io/basecamp/kamal:v2.12.0
	Log        func(string, ...any)

	mu sync.Mutex
}

func (k *Kamal) Join(ctx context.Context, ips []string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, ip := range ips {
		if err := waitSSH(ctx, ip, 90*time.Second); err != nil {
			return err
		}
	}
	if err := k.editHosts(func(h []string) []string {
		for _, ip := range ips {
			if !slices.Contains(h, ip) {
				h = append(h, ip)
			}
		}
		return h
	}); err != nil {
		return err
	}
	version, err := k.runningVersion(ctx)
	if err != nil {
		return err
	}
	// Burst hosts get the version already running on the primary, not
	// whatever the app directory's HEAD is.
	_, err = k.kamal(ctx, "deploy", "--skip-push", "--version="+version,
		"--roles="+k.Role, "--hosts="+strings.Join(ips, ","))
	return err
}

func (k *Kamal) Drain(ctx context.Context, ips []string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	// `app stop` sends SIGTERM and waits drain_timeout before SIGKILL, so
	// workers finish the job they hold. Kamal runs it on all hosts in
	// parallel, so draining six servers takes as long as the longest job.
	_, err := k.kamal(ctx, "app", "stop", "--roles="+k.Role, "--hosts="+strings.Join(ips, ","))
	return err
}

func (k *Kamal) Forget(ip string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.editHosts(func(h []string) []string {
		return slices.DeleteFunc(h, func(s string) bool { return s == ip })
	})
}

// runningVersion reads the version from the role's container on the primary.
// Kamal names containers <service>-<role>-<version>.
func (k *Kamal) runningVersion(ctx context.Context) (string, error) {
	prefix := k.Service + "-" + k.Role + "-"
	out, err := exec.CommandContext(ctx, "ssh", sshArgs(k.SSHKey, k.Primary,
		fmt.Sprintf("docker ps --filter label=service=%s --filter label=role=%s --format '{{.Names}}'", k.Service, k.Role))...).Output()
	if err != nil {
		return "", fmt.Errorf("read running version on primary %s: %w", k.Primary, err)
	}
	for _, name := range strings.Fields(string(out)) {
		if v, ok := strings.CutPrefix(name, prefix); ok && v != "" {
			return v, nil
		}
	}
	return "", fmt.Errorf("no running %s container on primary %s", prefix+"*", k.Primary)
}

func (k *Kamal) kamal(ctx context.Context, args ...string) ([]byte, error) {
	dir, err := filepath.Abs(k.Dir)
	if err != nil {
		return nil, err
	}
	key, err := filepath.Abs(k.SSHKey)
	if err != nil {
		return nil, err
	}
	full := append([]string{"run", "--rm", "--network", "host",
		"-v", dir + ":/workdir",
		"-v", "/var/run/docker.sock:/var/run/docker.sock",
		"-v", key + ":/ssh/id_ed25519:ro",
		k.Image}, args...)
	if k.ConfigFile != "" {
		full = append(full, "--config-file="+k.ConfigFile)
	}
	if k.Log != nil {
		k.Log("kamal " + strings.Join(args, " "))
	}
	out, err := exec.CommandContext(ctx, "docker", full...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("kamal %s: %w\n%s", strings.Join(args, " "), err, tail(out, 15))
	}
	return out, nil
}

func (k *Kamal) editHosts(f func([]string) []string) error {
	b, err := os.ReadFile(k.HostsFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	hosts := strings.Fields(string(b))
	hosts = f(hosts)
	content := strings.Join(hosts, "\n")
	if content != "" {
		content += "\n"
	}
	return os.WriteFile(k.HostsFile, []byte(content), 0o644)
}

func sshArgs(key, ip, cmd string) []string {
	return []string{"-i", key, "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=3", "-o", "LogLevel=ERROR", "root@" + ip, cmd}
}

func waitSSH(ctx context.Context, ip string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", ip+":22", 2*time.Second)
		if err == nil {
			c.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return fmt.Errorf("%s: ssh not reachable after %s", ip, timeout)
}

func tail(b []byte, n int) string {
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return string(bytes.Join(lines, []byte("\n")))
}

// Fake records calls, for tests.
type Fake struct {
	mu       sync.Mutex
	Joined   []string
	Drained  []string
	Drains   [][]string // one entry per Drain call
	Forgot   []string
	FailJoin bool
}

func (f *Fake) Join(_ context.Context, ips []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.FailJoin {
		return errors.New("fake join failure")
	}
	f.Joined = append(f.Joined, ips...)
	return nil
}

func (f *Fake) Drain(_ context.Context, ips []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Drained = append(f.Drained, ips...)
	f.Drains = append(f.Drains, slices.Clone(ips))
	return nil
}

func (f *Fake) Forget(ip string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Forgot = append(f.Forgot, ip)
	return nil
}
