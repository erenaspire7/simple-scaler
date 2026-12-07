package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"strings"
	"time"
)

// OrbStack emulates a cloud provider with local OrbStack machines.
//
// Servers are copy-on-write clones of a golden machine that already has SSH,
// Docker and cloud-init disabled (see SPEC.md), so one is reachable in ~4s.
// BootDelay and FailRate make it behave more like a real cloud, where creating
// a server from a snapshot takes about a minute and sometimes fails.
type OrbStack struct {
	Golden    string        // machine to clone, e.g. "scaler-golden"
	Prefix    string        // ownership marker, e.g. "burst-"
	BootDelay time.Duration // added to every Create
	FailRate  float64       // 0..1, chance that Create fails after cloning

	run func(ctx context.Context, args ...string) ([]byte, error)
}

func (o *OrbStack) orb(ctx context.Context, args ...string) ([]byte, error) {
	if o.run != nil {
		return o.run(ctx, args...)
	}
	out, err := exec.CommandContext(ctx, "orb", args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("orb %s: %w: %s", strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return out, nil
}

func (o *OrbStack) Create(ctx context.Context, name string) (Server, error) {
	if !strings.HasPrefix(name, o.Prefix) {
		return Server{}, fmt.Errorf("name %q lacks owned prefix %q", name, o.Prefix)
	}
	if _, err := o.orb(ctx, "clone", o.Golden, name); err != nil {
		return Server{}, err
	}
	if _, err := o.orb(ctx, "start", name); err != nil {
		return Server{}, err
	}
	if o.FailRate > 0 && rand.Float64() < o.FailRate {
		// Leave the machine behind on purpose: a real cloud can fail after
		// billing starts, and the reaper has to find it.
		return Server{}, errors.New("injected create failure")
	}
	select {
	case <-time.After(o.BootDelay):
	case <-ctx.Done():
		return Server{}, ctx.Err()
	}
	// The IP shows up in `orb list` a moment after start.
	for range 40 {
		servers, err := o.List(ctx)
		if err != nil {
			return Server{}, err
		}
		for _, s := range servers {
			if s.Name == name && s.IP != "" {
				return s, nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return Server{}, fmt.Errorf("%s: no IP after start", name)
}

type orbMachine struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State string `json:"state"`
}

func (o *OrbStack) List(ctx context.Context) ([]Server, error) {
	// JSON has IDs but no IPs; the text listing has IPs in the last column.
	js, err := o.orb(ctx, "list", "-f", "json")
	if err != nil {
		return nil, err
	}
	var machines []orbMachine
	if err := json.Unmarshal(js, &machines); err != nil {
		return nil, fmt.Errorf("parse orb list: %w", err)
	}
	txt, err := o.orb(ctx, "list")
	if err != nil {
		return nil, err
	}
	ips := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(txt))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) >= 2 && looksLikeIPv4(f[len(f)-1]) {
			ips[f[0]] = f[len(f)-1]
		}
	}
	var out []Server
	for _, m := range machines {
		if !strings.HasPrefix(m.Name, o.Prefix) {
			continue
		}
		created, err := ulidTime(m.ID)
		if err != nil {
			return nil, fmt.Errorf("machine %s: %w", m.Name, err)
		}
		out = append(out, Server{ID: m.Name, Name: m.Name, IP: ips[m.Name], CreatedAt: created})
	}
	return out, nil
}

func (o *OrbStack) Delete(ctx context.Context, id string) error {
	if !strings.HasPrefix(id, o.Prefix) {
		return fmt.Errorf("refusing to delete %q: not owned (prefix %q)", id, o.Prefix)
	}
	_, err := o.orb(ctx, "delete", "-f", id)
	return err
}

func looksLikeIPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" || len(p) > 3 || strings.Trim(p, "0123456789") != "" {
			return false
		}
	}
	return true
}

// ulidTime decodes the millisecond timestamp in a ULID's first 10 characters.
// OrbStack machine IDs are ULIDs, which is the only creation time it exposes.
func ulidTime(id string) (time.Time, error) {
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	if len(id) != 26 {
		return time.Time{}, fmt.Errorf("not a ULID: %q", id)
	}
	var ms uint64
	for _, c := range strings.ToUpper(id[:10]) {
		i := strings.IndexRune(alphabet, c)
		if i < 0 {
			return time.Time{}, fmt.Errorf("not a ULID: %q", id)
		}
		ms = ms<<5 | uint64(i)
	}
	return time.UnixMilli(int64(ms)), nil
}
