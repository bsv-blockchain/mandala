#!/usr/bin/env bash
# Overlay performance pipeline: a user's view of "send a transaction, get it processed" (POST /submit → 200 STEAK
# with the admission signature), plus server-side profiles. See perf/README.md.
#
#   perf/run.sh [smoke|sweep|profile|realism|propagation|all]   (default: all)
#
# Every scenario boots a fresh overlay (its own NODE_NAME) against a dedicated Mongo container, pinned to its own
# CPUs, drives it with cmd/loadgen and writes <scenario>.json, <scenario>.txt and, where profiled, pprof output
# under $OUT.
set -euo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
ROOT=$(cd "$HERE/.." && pwd)
SUITE=${1:-all}

OUT=${OUT:-$HERE/results/$(date +%Y%m%d-%H%M%S)}
OVERLAY_CPUS=${OVERLAY_CPUS:-0-7}       # the overlay "pod": GOMAXPROCS follows the count
MONGO_CPUS=${MONGO_CPUS:-16-23}
LOADGEN_CPUS=${LOADGEN_CPUS:-32-63}
MONGO_PORT=${MONGO_PORT:-27117}
MONGO_CONTAINER=${MONGO_CONTAINER:-mandala-perf-mongo}
MONGO_IMAGE=${MONGO_IMAGE:-mongo:7}
OVERLAY_PORT=${OVERLAY_PORT:-18081}
PPROF_PORT=${PPROF_PORT:-16061}
MOCK_PORT=${MOCK_PORT:-13099}
SWEEP=${SWEEP:-"1 4 16 32 64 128 256"}
SWEEP_SECONDS=${SWEEP_SECONDS:-20}
# fanout: every transfer spends its own coin (shallow unmined ancestry, the steady state of many holders);
# chain: each worker re-spends its change (a hot coin whose unmined ancestry, and stored BEEF, grows every tx)
SHAPE=${SHAPE:-fanout}
LONG_SECONDS=${LONG_SECONDS:-180}

# The kit's fixed parties (internal/mandalatest): the overlay key 0x0a×32 and the trusted issuer 0x66×32.
OVERLAY_KEY=$(printf '0a%.0s' $(seq 32))
ISSUER_KEY=035ab4689e400a4a160cf01cd44730845a54768df8547dcdf073d964f109f18c30
CALLBACK_TOKEN=perf-callback-token

MONGO_URL="mongodb://127.0.0.1:$MONGO_PORT"
BIN="$OUT/bin"
mkdir -p "$OUT" "$BIN"
export PATH="$PATH:/usr/local/go/bin"

cpu_count() { # "0-7" or "0-3,8-11" -> 8
	local n=0 part
	IFS=, read -ra parts <<<"$1"
	for part in "${parts[@]}"; do
		if [[ $part == *-* ]]; then n=$((n + ${part#*-} - ${part%-*} + 1)); else n=$((n + 1)); fi
	done
	echo "$n"
}

cpu_max() { # "0-7" or "0-3,8-11" -> 11
	local m=0 part hi
	IFS=, read -ra parts <<<"$1"
	for part in "${parts[@]}"; do
		hi=${part#*-}
		((hi > m)) && m=$hi
	done
	echo "$m"
}

for set in "$OVERLAY_CPUS" "$MONGO_CPUS" "$LOADGEN_CPUS"; do
	if (($(cpu_max "$set") >= $(nproc))); then
		echo "cpu set $set needs more than this host's $(nproc) cpus: set OVERLAY_CPUS, MONGO_CPUS and LOADGEN_CPUS" >&2
		exit 1
	fi
done

log() { printf '\033[1m[perf %s]\033[0m %s\n' "$(date +%H:%M:%S)" "$*" >&2; }

build() {
	log "building overlay and loadgen"
	(cd "$ROOT" && go build -o "$BIN/overlay" ./cmd/overlay && go build -o "$BIN/loadgen" ./cmd/loadgen)
	git -C "$ROOT" rev-parse --short HEAD >"$OUT/commit" 2>/dev/null || true
	{
		echo "overlay cpus: $OVERLAY_CPUS ($(cpu_count "$OVERLAY_CPUS")), mongo cpus: $MONGO_CPUS, loadgen cpus: $LOADGEN_CPUS"
		echo "mongo: $MONGO_IMAGE; host: $(nproc) cpus, $(uname -r); load at start: $(cut -d' ' -f1-3 /proc/loadavg)"
		lscpu 2>/dev/null | grep -m1 'Model name' || true
	} >"$OUT/environment.txt"
}

start_mongo() {
	if docker inspect -f '{{.State.Running}}' "$MONGO_CONTAINER" 2>/dev/null | grep -q true; then
		docker update --cpuset-cpus "$MONGO_CPUS" "$MONGO_CONTAINER" >/dev/null # environment.txt records MONGO_CPUS
		return
	fi
	docker rm -fv "$MONGO_CONTAINER" >/dev/null 2>&1 || true # -v: the image declares data volumes
	log "starting $MONGO_CONTAINER on 127.0.0.1:$MONGO_PORT (cpus $MONGO_CPUS)"
	docker run -d --name "$MONGO_CONTAINER" --cpuset-cpus "$MONGO_CPUS" -p "127.0.0.1:$MONGO_PORT:27017" "$MONGO_IMAGE" >/dev/null
	for _ in $(seq 60); do
		docker exec "$MONGO_CONTAINER" mongosh --quiet --eval 'db.runCommand({ping:1}).ok' 2>/dev/null | grep -q 1 && return
		sleep 1
	done
	echo "mongo did not come up" >&2
	exit 1
}

OVERLAY_PID=
READY=
# start_overlay NODE ARCADE(0|1) LOG [PPROF(0|1)] — boots the overlay and waits for /health/ready; sets OVERLAY_PID
# and READY (seconds to ready). Never call it in $(…): the PID must reach this shell so stop_overlay can stop it.
# PPROF=1 serves pprof, which also turns on block and mutex profiling: only for scenarios that take profiles.
start_overlay() {
	local node=$1 arcade=$2 logf=$3 pprof=${4:-0}
	local -a env=(NODE_NAME="$node" SERVER_PRIVATE_KEY="$OVERLAY_KEY" HOSTING_URL="http://127.0.0.1:$OVERLAY_PORT"
		MONGO_URL="$MONGO_URL" NETWORK=test MANDALA_ISSUER_KEYS="[\"$ISSUER_KEY\"]" PORT="$OVERLAY_PORT"
		GOMAXPROCS="$(cpu_count "$OVERLAY_CPUS")" ADMIN_API_TOKEN=perf)
	[[ $pprof == 1 ]] && env+=(PPROF_ADDR="127.0.0.1:$PPROF_PORT")
	if [[ $arcade == 1 ]]; then
		env+=(ARCADE_URL="http://127.0.0.1:$MOCK_PORT" ARCADE_CALLBACK_TOKEN="$CALLBACK_TOKEN")
	fi
	local port
	for port in "$OVERLAY_PORT" "$PPROF_PORT" "$MOCK_PORT"; do
		if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
			echo "port $port is already in use (a leftover overlay or loadgen?): refusing to measure the wrong process" >&2
			exit 1
		fi
	done
	local t0
	t0=$(date +%s.%N)
	env "${env[@]}" taskset -c "$OVERLAY_CPUS" "$BIN/overlay" >>"$logf" 2>&1 &
	OVERLAY_PID=$!
	for _ in $(seq 6000); do
		if curl -fs -o /dev/null "http://127.0.0.1:$OVERLAY_PORT/health/ready"; then
			READY=$(echo "$(date +%s.%N) - $t0" | bc)
			return
		fi
		if ! kill -0 "$OVERLAY_PID" 2>/dev/null; then
			echo "overlay died; see $logf" >&2
			exit 1
		fi
		sleep 0.1
	done
	echo "overlay not ready after 600s; see $logf" >&2
	exit 1
}

stop_overlay() {
	[[ -n $OVERLAY_PID ]] || return 0
	kill "$OVERLAY_PID" 2>/dev/null || true
	wait "$OVERLAY_PID" 2>/dev/null || true
	OVERLAY_PID=
}
trap stop_overlay EXIT

drop_db() { docker exec "$MONGO_CONTAINER" mongosh --quiet "$1_lookup_services" --eval 'db.dropDatabase()' >/dev/null; }

# pprof_tops DIR — text views of the captured profiles next to them.
pprof_tops() {
	local d=$1
	[[ -f $d/cpu.pb.gz ]] || return 0
	go tool pprof -top -nodecount=60 "$BIN/overlay" "$d/cpu.pb.gz" >"$d/cpu-top.txt" 2>/dev/null || true
	go tool pprof -top -cum -nodecount=80 "$BIN/overlay" "$d/cpu.pb.gz" >"$d/cpu-cum.txt" 2>/dev/null || true
	for p in mutex block allocs; do
		[[ -f $d/$p.pb.gz ]] && go tool pprof -top -cum -nodecount=50 "$BIN/overlay" "$d/$p.pb.gz" >"$d/$p-top.txt" 2>/dev/null || true
	done
	# wall-clock view: where goroutines sit, summed over the per-second snapshots
	if compgen -G "$d/goroutine-*.pb.gz" >/dev/null; then
		go tool pprof -top -cum -nodecount=80 "$BIN/overlay" "$d"/goroutine-*.pb.gz >"$d/goroutine-cum.txt" 2>/dev/null || true
	fi
}

# scenario NAME ARCADE(0|1) [loadgen flags…]
scenario() {
	local name=$1 arcade=$2
	shift 2
	local node="perf_${name//[^a-zA-Z0-9]/_}_$$"
	local logf="$OUT/$name.overlay.log"
	log "scenario $name: $*"
	local pprof=0
	[[ " $* " == *" -pprof "* ]] && pprof=1
	start_overlay "$node" "$arcade" "$logf" "$pprof"
	local ready=$READY
	local -a mock=()
	[[ $arcade == 1 ]] && mock=(-mock-arcade "127.0.0.1:$MOCK_PORT" -callback-token "$CALLBACK_TOKEN")
	# Mongo's CPU and disk writes come from its cgroup (v2, systemd docker driver); loadgen refuses a missing one
	local cg
	cg=/sys/fs/cgroup/system.slice/docker-$(docker inspect -f '{{.Id}}' "$MONGO_CONTAINER").scope
	# a failed scenario is reported and the suite goes on: its overlay is stopped and its database dropped below
	if ! taskset -c "$LOADGEN_CPUS" "$BIN/loadgen" -url "http://127.0.0.1:$OVERLAY_PORT" -mongo "$MONGO_URL" -node "$node" \
		-out "$OUT/$name.json" -profile-dir "$OUT/$name.profiles" -overlay-pid "$OVERLAY_PID" -mongo-cgroup "$cg" "${mock[@]}" "$@" 2>"$OUT/$name.loadgen.log" | tee "$OUT/$name.txt"; then
		log "scenario $name FAILED: see $OUT/$name.loadgen.log"
		echo "FAILED" >>"$OUT/$name.txt"
	fi
	echo "boot to ready (empty db): ${ready}s" >>"$OUT/$name.txt"
	stop_overlay
	pprof_tops "$OUT/$name.profiles"
	if [[ ${KEEP_DB:-0} == 1 ]]; then echo "$node" >"$OUT/$name.node"; else drop_db "$node"; fi
}

suite_smoke() {
	# 20ms blocks keep each chain 1-2 deep: a deeper one makes callbacks crawl (see suite_propagation)
	scenario smoke 1 -workers 8 -txs 20 -post-issues 3 -block-interval 20ms
}

suite_sweep() {
	local w txs
	for w in $SWEEP; do
		# enough coins for ~1500 tps (at most ~100 tps per worker) for the whole window
		txs=$(((1500 * SWEEP_SECONDS) / w + 20))
		txs=$((txs > 100 * SWEEP_SECONDS ? 100 * SWEEP_SECONDS : txs))
		scenario "sweep-$SHAPE-w$w" 1 -shape "$SHAPE" -workers "$w" -txs "$txs" -duration "${SWEEP_SECONDS}s" -post-issues 0
	done
}

suite_profile() {
	local w=${PROFILE_WORKERS:-64}
	scenario "profile-$SHAPE-w$w" 1 -shape "$SHAPE" -workers "$w" -txs $((40000 / w)) -duration 40s -post-issues 0 \
		-pprof "http://127.0.0.1:$PPROF_PORT" -profile-delay 5s -profile-seconds 20 -trace-seconds 2
	scenario "mongo-ops-$SHAPE" 1 -shape "$SHAPE" -workers 4 -txs 50 -post-issues 0 -mongo-profile
}

suite_realism() {
	# Arcade with a realistic broadcast latency and full SPV against Chaintracks. No blocks: with go-overlay-services
	# v1.3.7 a MINED callback costs ~2^depth of the unmined chain below it (suite propagation), so busy chains plus
	# blocks never finish.
	scenario arcade-30ms 1 -workers 64 -txs 600 -duration 60s -post-issues 0 -arcade-latency 30ms \
		-pprof "http://127.0.0.1:$PPROF_PORT" -profile-delay 15s -profile-seconds 30
	# nothing gets mined: every BEEF (submitted and stored) carries the whole chain
	scenario unmined-w16 0 -workers 16 -txs 200 -chain unmined -post-issues 0 \
		-pprof "http://127.0.0.1:$PPROF_PORT" -profile-delay 20s -profile-seconds 15
	# many tokens: is anything per-token hot?
	scenario tokens8-w64 0 -workers 64 -tokens 8 -txs 400 -duration 30s -post-issues 0
	# history growth: a long run, then mint latency on a large holder set, then the boot (maintenance) time
	KEEP_DB=1 scenario "long-w64" 0 -workers 64 -txs $((1500 * LONG_SECONDS / 64 + 50)) -duration "${LONG_SECONDS}s" -post-issues 20
	local node
	node=$(cat "$OUT/long-w64.node")
	log "restart on the long run's database: boot maintenance over its history"
	start_overlay "$node" 0 "$OUT/long-w64-restart.overlay.log"
	local ready=$READY
	stop_overlay
	echo "boot to ready over long-w64's history: ${ready}s" | tee "$OUT/long-w64-restart.txt"
	grep -E 'owner index|refold|sweep|balances' "$OUT/long-w64-restart.overlay.log" >>"$OUT/long-w64-restart.txt" || true
	drop_db "$node"
}

suite_propagation() {
	# One holder sends a chain of D transfers inside one block interval; the block then lands and Arcade delivers the
	# MINED callbacks one at a time, oldest first. The engine propagates each proof to every unmined descendant
	# (propagateMerkleProofToConsumers): this measures how the callback cost grows with the depth of the chain.
	local d
	for d in ${PROPAGATION_DEPTHS:-1 2 3 4 5 6 7 8}; do
		scenario "propagation-d$d" 1 -workers 1 -txs "$d" -post-issues 0 -block-interval 1h -callback-concurrency 1
	done
}

build
start_mongo
case $SUITE in
smoke) suite_smoke ;;
sweep) suite_sweep ;;
profile) suite_profile ;;
realism) suite_realism ;;
propagation) suite_propagation ;;
all)
	suite_smoke
	suite_sweep
	suite_profile
	suite_realism
	suite_propagation
	;;
*)
	echo "usage: $0 [smoke|sweep|profile|realism|propagation|all]" >&2
	exit 2
	;;
esac
python3 "$HERE/summarize.py" "$OUT" | tee "$OUT/summary.md"
log "results in $OUT"
