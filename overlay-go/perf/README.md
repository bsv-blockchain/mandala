# Overlay performance pipeline

Measures what a user sees when sending a token transaction: `POST /submit` until the overlay answers 200 with a
STEAK that admits the outputs and carries the BRC-207 admission signature. Alongside, it collects server profiles
(pprof), Mongo operation counts, and storage growth.

```bash
overlay-go/perf/run.sh            # every suite (about 20 minutes)
overlay-go/perf/run.sh smoke      # one short run with Arcade + blocks: does the pipeline work?
overlay-go/perf/run.sh sweep      # throughput/latency vs concurrency (SWEEP="1 4 16 32 64 128 256")
overlay-go/perf/run.sh profile    # pprof at saturation + a Mongo-profiler breakdown of every op per transfer
overlay-go/perf/run.sh realism    # Arcade latency, unmined chains, 8 tokens, a long run and the restart after it
overlay-go/perf/run.sh propagation  # cost of a MINED callback vs the depth of the unmined chain below it
```

Results land in `perf/results/<timestamp>/` (git-ignored): `<scenario>.json` (full report), `<scenario>.txt`
(summary), `<scenario>.overlay.log`, `<scenario>.profiles/` (pprof files plus `*-top.txt` text views) and
`summary.md`. Open a profile with `go tool pprof -http=: <dir>/bin/overlay <dir>/<scenario>.profiles/cpu.pb.gz`.

Requires Docker, Go 1.26, `taskset`, `bc` and `python3`.

## What runs

- **Mongo**: a dedicated `mongo:7` container (`mandala-perf-mongo`, `127.0.0.1:27117`, pinned to `MONGO_CPUS`). It stays
  up between runs; remove it with its data volume (`docker rm -fv mandala-perf-mongo`): a run writes tens of GB.
- **Overlay**: the real `cmd/overlay` binary, a fresh `NODE_NAME` per scenario, pinned to `OVERLAY_CPUS`
  (default 8 cores, `GOMAXPROCS` to match). `PPROF_ADDR` turns on its pprof listener; `run.sh` sets it
  only for scenarios that take profiles (`-pprof`), since it also turns on block and mutex profiling.
- **cmd/loadgen**: deploys tokens, issues one coin per worker, signs chains of holder transfers (1 input,
  2 outputs, the wallet module's outputs-only envelope under p color derivations, real BRC-42 locks and
  BRC-72 linkage), then submits them closed-loop: each worker waits for its previous answer. Pinned to
  `LOADGEN_CPUS`. Transactions are signed before the measured phase, so client CPU is not in the numbers.
- **Mock Arcade** (inside loadgen, `-mock-arcade`): `POST /tx` with a set latency, Chaintracks header lookups
  that answer the roots of the fake blocks loadgen's transactions claim (so the overlay runs full SPV), and
  with `-block-interval` a miner that POSTs MINED callbacks with merkle paths to the overlay's `/arc-ingest`.
- **Shapes**: `-shape fanout` (the default for `sweep` and `profile`) splits each worker's coin into one coin
  per transfer at setup, with fan-outs of 8 outputs, so every transfer spends a coin whose unmined ancestry is one
  ordinary transaction. That is the steady state of many holders each sending about once per block.
  `-shape chain` (realism suite) has each worker re-spend its own change: a hot wallet whose unmined chain grows
  with every send.
- **Chains**: `-chain mined` gives every transaction a fake proof as soon as it is built, so each submitted BEEF
  is the transaction plus two proven parents. The overlay only learns a proof from a MINED callback, so without
  one its *stored* BEEF still grows along the chain: the engine merges each input's stored BEEF into the new
  one. `-chain unmined` never mines anything.
- **Settling setup**: with `-callback-token` (the overlay's `ARCADE_CALLBACK_TOKEN`), each setup transaction
  (deploy, issue, fan-out) gets its MINED callback right after admission, before anything spends it, so the
  transfers are not built on an unproven setup chain. A proof delivered later, once descendants exist, costs
  about 2^depth (`propagation` suite).

The overlay must use the kit's keys (`internal/mandalatest`): `SERVER_PRIVATE_KEY` = `0a` × 32 and
`MANDALA_ISSUER_KEYS='["035ab4689e400a4a160cf01cd44730845a54768df8547dcdf073d964f109f18c30"]'`. `run.sh` sets them.

## Report fields

`resources` (`-overlay-pid`, `-mongo-cgroup`; `run.sh` passes both) is the server cost of the transfer phase
alone, per admitted transfer: overlay CPU (from `/proc/<pid>/stat`), Mongo CPU and Mongo disk writes (from the
container's cgroup), plus the average cores each used. The cgroup path assumes cgroup v2 and docker's systemd
driver; `loadgen` refuses a path without `cpu.stat` rather than report zero.

Per phase (`deploy`, `issue`, `fanout`, `transfer`, `post-issue`, `arc-ingest`): ok/failed with error classes, TPS,
latency mean/p50/p90/p99/max, submitted BEEF size, completions per second. `mongo.perTx`: serverStatus deltas
per admitted transfer (opcounters, documents, keys/docs scanned). `mongo.bytesPerTxByCollection`: data growth per
transfer. `mongoOps` (with `-mongo-profile`): every Mongo op of the transfer phase grouped by collection, op and
filter shape, per transfer, with its plan.

## Caveats

- It is one host: overlay, Mongo and loadgen share memory bandwidth, and other jobs on the host add noise. Pin
  disjoint CPUs and read `environment.txt` (load average at start).
- Mongo runs in a container without a volume and without replication. A production replica set with
  `w: majority` adds a network round trip to every write. Multiply the per-transfer operation count by that RTT.
- The mock miner delivers a MINED callback only for transactions the overlay has admitted: the overlay broadcasts
  inside `/submit` before it commits, and a proof that arrives in that gap finds nothing to update.
- The mock Arcade answers instantly unless `-arcade-latency` is set, and its Chaintracks is a local map.
