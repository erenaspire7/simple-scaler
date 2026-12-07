# simple-scaler v1: burst autoscaling for Kamal

One cheap VPS most of the time, up to ~10 during a burst, and back to one,
without adopting Kubernetes.

## Why this exists

People who self-host on cheap VPSes (Hetzner and similar) to keep costs low hit
the same gap:

- **Coolify** can deploy an app to servers you have connected yourself. Its docs
  leave the load balancer, and the decision to add or remove servers, to you.
- **Kamal** deploys to a fixed list of hosts in `deploy.yml`. Nothing adds or
  removes hosts based on load.
- **Automatic node scaling on Hetzner** exists, but only inside Kubernetes
  (hetzner-k3s, kube-hetzner, Karpenter, Cluster Autoscaler) or Nomad.
- **CI runner autoscalers** (GitLab, Drone, GitHub Actions on Hetzner) burst
  servers well, but only for CI jobs.

simple-scaler is a small controller that sits next to Kamal. It watches load,
creates servers from a snapshot, runs Kamal against them, and removes them when
the burst is over.

**Not a fit** if one bigger server would do. Resizing a Hetzner server is cheap
and easy, so scale up before scaling out. This is for workloads that come in
bursts: media or AI processing, imports, launch spikes.

### Why not Cloudflare Workers, Containers or Modal?

Serverless is often the right answer for bursty work. simple-scaler is for the
case where the app already lives on a VPS:

- **Locality:** burst workers on the same provider sit next to the primary's
  database and queue. A serverless burst means a second platform, a second
  deploy pipeline, and jobs reaching back across the internet.
- **Limits:** Workers have tight CPU-time and memory limits, and a queue
  consumer gets 15 minutes. Long or heavy jobs don't fit. Containers and Modal
  lift those limits, but they're a different runtime and price model.
- **Cost:** per-second billing with scale-to-zero wins for short, rare spikes.
  Hourly VPS pricing usually costs less per CPU-hour for bursts lasting tens of
  minutes to hours.
- **No lock-in:** burst workers run the primary's Docker image, deployed the
  same way. A new provider is one `Provider` implementation.

Use serverless instead when there's no VPS baseline, when bursts are short and
rare, or when scale-to-zero matters more than cost per CPU-hour.

## v1 scope

- **Workload: queue workers only.** Scale on how many jobs are waiting in a
  Redis list. Workers pull jobs, so no load balancer is needed, and removing a
  worker is safe: it finishes its current job, then exits.
- **Web traffic is v2.** That needs a load balancer in front, and requests
  drained before a server is removed.
- **Stateful pieces never burst.** The database and the queue stay on the
  primary server. Only stateless workers burst.

## How it works

```
             queue depth (Redis LLEN)
                      │
            ┌─────────▼─────────┐  decisions + reasons → log
            │   controller      │
            │  (reconcile loop) │
            └──┬────────────┬───┘
     create/list/delete     │ kamal deploy --hosts=<ip> --version=<running>
               │            │ kamal app stop/remove --hosts=<ip>
     ┌─────────▼──┐    ┌────▼──────┐
     │  Provider  │    │   Kamal   │
     ├────────────┤    └───────────┘
     │ OrbStack   │  local, free (dev + tests)
     │ Hetzner    │  real servers, real bills
     └────────────┘
```

Every tick, the controller:

1. Reads the queue depth and lists every server the provider says carries its
   tag.
2. Compares the desired count with what exists, after cooldowns and limits.
3. Scales up: creates a server from the snapshot, waits for SSH and Docker, then
   deploys the **running** version to that host only.
4. Scales down: stops the workers on that host, waits for in-flight jobs (up to
   a deadline), removes it with Kamal, then deletes the server.
5. Logs the decision with its reason, e.g.
   `queue 412 > 50/worker × 3 → 3→8 (cap 10)`.

### Provider interface

```
create(name, tags) → {id, ip}
list(tags)         → [{id, name, ip, created_at}]
delete(id)
```

- **OrbStack:** `orb clone <golden> <name>` then `orb start`; the IP comes from
  `orb list`. Optional injected boot delay and failure rate, to imitate a real
  cloud.
- **Hetzner:** the hcloud API, creating from a snapshot, with labels as tags.

## Safety rules (the product)

- **Hard limits:** the most burst servers allowed, and the most euros of burst
  spend per month. The controller refuses to scale past either.
- **Reaper:** every burst server is tagged and has a maximum lifetime. Each tick
  reconciles against `provider.list()`, so servers left behind by a crash are
  found and deleted.
- **Billing-aware removal:** Hetzner bills by the hour. Keep an idle server
  until its paid hour is almost up, in case the queue grows again.
- **Cooldowns and steady decisions:** separate up and down cooldowns, and scale
  down only after demand has stayed low for a set time.
- **Failure handling:** a failed create or deploy means delete the server, back
  off, and count it against the limits. A server is never left half-joined.
- **Explainable:** every decision is logged with its inputs and reason.

## What the spike proved (2026-12-07, OrbStack on an M-series Mac)

| Step | Time |
|---|---|
| `orb create` + cloud-init + Docker install, from nothing | ~320s |
| `orb clone` from a golden image, to SSH + Docker ready (by IP) | ~4s (3 runs: 4.3, 3.8, 4.2) |
| `kamal deploy --hosts=<new ip> --skip-push --version=<running>` | ~23s (first deploy to that host, including image pull) |
| Initial `kamal setup` on 3 hosts | ~90s |

Findings that shape the design:

1. **A golden image is required.** Building a server from scratch takes about
   five minutes. Start from a snapshot with Docker already installed. On
   Hetzner that's a server snapshot; on OrbStack it's `orb clone`.
2. **Turn cloud-init off in the golden image**, or every clone re-runs it and
   locks the root account, which breaks SSH.
3. **Connect by IP, not by name.** New `*.orb.local` names took 20–110s to
   resolve on macOS. Hetzner's API returns the IP as well.
4. **Deploy the running version, not the latest commit.** Kamal labels each
   image with the git commit, so a new host must get the version that is
   already running.
5. **Kamal works from its Docker image** (`ghcr.io/basecamp/kamal`, 2.12) with
   `--network host` and Kamal's local registry, so no Ruby 3 install is needed.

## End-to-end results (2026-12-07, OrbStack, `scripts/e2e-orbstack.sh`)

Settings: 20 jobs per worker, 1 base worker, max 6 burst, 2-minute billing
period (compressed), 30s removal window.

| Test | Load | Result |
|---|---|---|
| Basic burst | 400 × 1.5s | 6 servers joined in 12.6s; done in 95s (one worker alone: 600s); 400/400, 0 duplicates; all removed |
| Removal mid-job | 120 × 15s | 120/120, 0 duplicates. Each removal took ~15s: SIGTERM, the job finishes, exit. Kamal's `drain_timeout: 30` was honoured over Docker's 10s default. Idle servers were held until their paid period's last 30s |
| `kill -9` controller mid-burst | 400 × 1.5s | The restarted controller adopted all 6 servers on its first tick and re-joined them in ~12s, with no duplicate servers; 400/400; ledger costed each server once |
| 30% create failures + 45s boot delay | 400 × 1.5s | 4 of 6 creates succeeded (56s); the 2 failed machines were found as orphans next tick and adopted; 400/400 in 2m15s; all removed |

Improvements these exposed, both built since:

1. **Removals ran one at a time** (draining 6 busy servers took ~90s and
   blocked the loop). Now one `kamal app stop` drains them all at once, and
   deletes run in parallel.
2. **"Jobs per worker" ignored job duration** (the 15s test scaled down early
   and took 10m50s). Now the default mode is a drain-time target: enough workers
   to clear the queue within `target_drain`. It uses a moving average of job
   time that workers keep in Redis, falling back to `job_seconds`.

Re-run of the 15s test with both (120 × 15s, `target_drain: 2m`):

| | Before | After |
|---|---|---|
| Total time | 10m50s | **6m35s** |
| Jobs | 120/120 | 120/120, 0 duplicates |
| Removing 3 busy servers | ~45s (one after another) | **14.2s** (one job's time) |

Things it showed:

- **Cold start:** before any job has finished there's no measurement, so the
  first decision used the configured 1.5s and added 1 server. 25s later the
  measured 15s gave "15 workers" and it added 5 more. Set `job_seconds` close to
  reality, or persist the average between runs.
- **A real OrbStack failure** (not injected): `orb start` failed for one clone
  ("starting the container failed"), probably memory pressure with 7 VMs. The
  controller found the stopped machine on the next tick, deleted it and created
  a replacement.

## Still to verify

- [x] `deploy.yml` with dynamic hosts: ERB reads `.kamal/burst-hosts`, which
      the controller writes.
- [x] Draining a worker: `kamal app stop --hosts` honours `drain_timeout`
      (15s jobs, 0 lost).
- [ ] Time to ready on real Hetzner from a snapshot (one paid run at the end).
- [ ] Memory ceiling: how many burst VMs a laptop can hold locally (target 6–8).

## Results to publish (from a real run)

- How long from the queue spiking to the first extra worker taking jobs.
- Jobs lost during scale-down (target: 0).
- Burst cost vs keeping a server that large running all the time.
- Orphaned servers left after killing the controller mid-burst (target: 0).
