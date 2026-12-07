# simple-scaler

Burst autoscaling for [Kamal](https://kamal-deploy.org) apps on plain VPSes.
Run one cheap server most of the time; when the job queue backs up, add servers
from a snapshot, deploy the running version to them, and remove them once the
queue drains. No Kubernetes.

Coolify and Kamal deploy to servers you already have; neither adds or removes
servers based on load. Automatic node scaling on Hetzner exists, but only inside
Kubernetes or Nomad. This is the piece in between. See [SPEC.md](SPEC.md) for the
reasoning, the safety rules and spike measurements.

**Scope (v1):** stateless queue workers, scaled on the length of a Redis list.
Web traffic (load balancer plus request draining) is v2.

## How it decides

Every tick it reads the queue depth and the provider's list of servers it owns,
then:

- **Scales up** to `ceil(depth / jobs_per_worker) - base_workers` burst servers,
  capped by `max_burst` and the monthly budget, at most once per `up_cooldown`.
- **Scales down** only after demand has stayed low for `down_stable`, and only
  removes a server within `remove_window` of the end of its paid billing period.
  Removing a server earlier saves nothing.
- **Reaps** any server older than `max_lifetime`, busy or not.
- **Adopts** servers with its prefix that it didn't create (a crash mid-burst,
  a create that failed after the server started), then joins or deletes them.
- **Never leaves a half-joined server:** if Kamal fails on new hosts, they're
  deleted.

Every decision is logged with its reason:

```
decision reason="queue 380 / 20 per worker = 19 workers, 1 base → want 6 burst (cap 6), have 0; creating 6"
```

## Layout

| Path | What |
|---|---|
| `internal/policy` | Pure scaling decisions; most of the tests |
| `internal/controller` | Reconcile loop: observe, decide, act |
| `internal/provider` | `OrbStack` (local clones of a golden machine), `Fake` |
| `internal/deploy` | Kamal driver (Kamal's Docker image, so no Ruby needed) |
| `internal/ledger` | Server lifetimes on disk, for the monthly budget |
| `cmd/worker`, `cmd/loadgen` | Demo workload and load generator |
| `example/` | Demo Kamal app and scaler config |

## Run it locally (OrbStack)

1. Build the golden machine once (SPEC.md, "What the spike proved"). It's an
   Ubuntu machine with SSH, Docker, your public key for root, and cloud-init
   disabled, named `scaler-golden`.
2. Put the matching private key at `state/id_ed25519`.
3. `scripts/e2e-orbstack.sh`

The script clones a primary (Redis plus one worker), starts the controller,
pushes 400 jobs of 1.5s each, and waits until every burst server is gone. It
fails if any job is lost or any burst server is left.

```
go test ./...
```

## Roadmap

- [x] OrbStack provider and end-to-end tests (burst, removal mid-job,
      controller crash, injected failures; see SPEC.md)
- [x] Parallel drains; scaling on a target drain time
- [ ] **Hetzner provider:** create from a server snapshot via the hcloud API,
      with labels as ownership tags. Needs a Hetzner account and API token.
- [ ] **One real Hetzner run:** measure snapshot-to-ready time, the cost of a
      burst, and confirm the safety rules (budget cap, reaper) against real
      billing
- [ ] Persist the measured job time between runs (cold-start guess)
- [ ] v2: web traffic behind a load balancer, with request draining
