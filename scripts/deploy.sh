#!/usr/bin/env bash

# Zero-downtime deploy. The API runs in two PM2 slots (blue/green, see
# ecosystem.config.cjs). The new build starts in the idle slot beside the
# live one; once it serves, the old slot gets SIGUSR2: it stops accepting
# traffic, finishes the sessions it is running (bounded by
# HEPHAESTUS_DRAIN_TIMEOUT_SECONDS), and exits on its own.

set -euo pipefail

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

for command in go npm pm2 nc curl node flock; do
	if ! command -v "$command" >/dev/null 2>&1; then
		echo "deploy: required command not found: $command" >&2
		exit 1
	fi
done

if [[ ! -f .env ]]; then
	echo "deploy: missing $root/.env" >&2
	exit 1
fi

# ecosystem.config.cjs reads the proxy from the environment; take it from .env
# unless the caller already exported it.
for key in HEPHAESTUS_PROXY_URL HEPHAESTUS_NO_PROXY; do
	if [[ -z "${!key:-}" ]]; then
		value=$(sed -n "s/^${key}=//p" .env | tail -n 1)
		value=${value%\"}; value=${value#\"}; value=${value%\'}; value=${value#\'}
		if [[ -n "$value" ]]; then
			export "$key=$value"
		fi
	fi
done

api_port=9016
state_file=bin/active-slot

# Deploys and drain watchers share one lock: checking slot ownership and
# deleting a PM2 app must be atomic with respect to starting its successor.
mkdir -p bin
exec 9>bin/deploy.lock
flock -x 9
# Never let pm2 (or a daemon it forks) inherit the lock fd.
pm2() { command pm2 "$@" 9>&-; }

# pm2_status prints the PM2 status of an app, or "absent".
pm2_status() {
	pm2 jlist | node -e '
let input = "";
process.stdin.setEncoding("utf8");
process.stdin.on("data", (chunk) => { input += chunk; });
process.stdin.on("end", () => {
  const app = JSON.parse(input).find((candidate) => candidate.name === process.argv[1]);
  console.log(app ? app.pm2_env.status : "absent");
});
' "$1"
}

old_slot=""
if [[ -f "$state_file" ]]; then
	old_slot=$(<"$state_file")
fi
case "$old_slot" in
	blue) new_slot=green ;;
	green) new_slot=blue ;;
	*) old_slot=""; new_slot=blue ;;
esac
old_app=${old_slot:+hephaestus-api-$old_slot}
new_app=hephaestus-api-$new_slot

if [[ "$(pm2_status "$new_app")" == "online" ]]; then
	echo "deploy: $new_app is still draining a previous deploy; restarting it interrupts its remaining runs" >&2
fi

version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
mkdir -p bin
make build-server VERSION="$version" SERVER_OUT="bin/hephaestus-$new_slot"
make build-frontend

# The pre-slot app cannot share the port and has no drain, so its running
# sessions are interrupted once, on the first deploy with this script. It is
# only stopped here, keeping its PM2 definition, so a new build that fails
# its health check can hand the port back to it; it is deleted once the new
# slot serves.
legacy_status=$(pm2_status hephaestus-api)
if [[ "$legacy_status" != "absent" ]]; then
	echo "deploy: replacing legacy hephaestus-api app (its running sessions are interrupted)" >&2
	pm2 stop hephaestus-api >/dev/null
	# Any failure before the new slot is confirmed hands the port back.
	legacy_stopped=1
fi

# Tells a previous deploy's drain watcher that this slot is being started on
# purpose, so it does not mistake the new process for a revived old build.
deploying_marker=bin/deploying-$new_slot
touch "$deploying_marker"
cleanup() {
	status=$?
	rm -f "$deploying_marker"
	if [[ $status -ne 0 && -n "${legacy_stopped:-}" ]]; then
		pm2 start hephaestus-api >/dev/null 2>&1 || echo "deploy: legacy hephaestus-api failed to restart; the API is DOWN" >&2
	fi
}
trap cleanup EXIT

pm2 startOrRestart ecosystem.config.cjs --only "$new_app" --update-env

# Both slots share the port, so identify the new process by PID: each
# connection lands on either listener, and the new one only listens once
# fully initialized.
new_pid=""
ready=""
for attempt in $(seq 1 60); do
	new_pid=$(pm2 pid "$new_app")
	if [[ "$new_pid" =~ ^[1-9][0-9]*$ ]] && curl -fsS --max-time 2 "http://127.0.0.1:$api_port/healthz" 2>/dev/null | grep -q "\"pid\":\"$new_pid\"" &&
		[[ "$(pm2 pid "$new_app")" == "$new_pid" ]]; then
		ready=1
		break
	fi
	sleep 1
done
if [[ -z "$ready" ]]; then
	pm2 stop "$new_app" >/dev/null || true
	if [[ -n "$old_app" && "$(pm2_status "$old_app")" == "online" ]]; then
		echo "deploy: $new_app (pid $new_pid) did not answer on 127.0.0.1:$api_port; $old_app keeps serving" >&2
	elif [[ "$legacy_status" == "online" ]]; then
		echo "deploy: $new_app (pid $new_pid) did not answer on 127.0.0.1:$api_port; restarting legacy hephaestus-api" >&2
		legacy_stopped=""
		pm2 start hephaestus-api >/dev/null || echo "deploy: legacy hephaestus-api failed to restart; the API is DOWN" >&2
	else
		echo "deploy: $new_app (pid $new_pid) did not answer on 127.0.0.1:$api_port; no previous API process is running, so the API is DOWN" >&2
	fi
	exit 1
fi
# The new slot serves, so the legacy app must stay stopped from here on.
legacy_stopped=""
if [[ "$legacy_status" != "absent" ]]; then
	pm2 delete hephaestus-api >/dev/null
fi
echo "$new_slot" >"$state_file"

if [[ -n "$old_app" && "$(pm2_status "$old_app")" == "online" ]]; then
	old_pid=$(pm2 pid "$old_app")
	pm2 sendSignal SIGUSR2 "$old_app"
	echo "deploy: $old_app is draining; it exits once its running sessions finish"
	# Once the drained process exits, drop its slot from the saved process
	# list so a boot-time `pm2 resurrect` never starts the old build. If it
	# crashed while draining, PM2 revives the old build in the slot; that
	# process is deleted too. A slot started again by a later deploy (it is
	# the active slot, or that deploy is still starting it) is left alone.
	nohup bash -c '
		app=$1 pid=$2 slot=$3 root=$4
		while [[ "$(pm2 pid "$app" 2>/dev/null)" == "$pid" ]]; do sleep 2; done
		exec 9>"$root/bin/deploy.lock"
		flock -x 9
		# Guard every deletion branch, including a stopped/absent process.
		if [[ "$(cat "$root/bin/active-slot" 2>/dev/null)" == "$slot" || -e "$root/bin/deploying-$slot" ]]; then
			exit 0
		fi
		current=$(pm2 pid "$app" 2>/dev/null)
		if [[ -z "$current" || "$current" == 0 ]]; then
			pm2 delete "$app" && pm2 save
		else
			echo "deploy-drain-watch: $app exited while draining and PM2 revived the old build (pid $current); deleting it"
			pm2 delete "$app" && pm2 save
		fi
	' deploy-drain-watch "$old_app" "$old_pid" "$old_slot" "$root" 9>&- >>"$root/bin/deploy-drain-watch.log" 2>&1 &
fi

pm2 startOrRestart ecosystem.config.cjs --only hephaestus-web --update-env
pm2 save

for app in "$new_app" hephaestus-web; do
	if [[ "$(pm2_status "$app")" != "online" ]]; then
		echo "deploy: PM2 application not online: $app" >&2
		exit 1
	fi
done

# The restarted web app needs a moment to bind; retry for up to 30s.
for attempt in $(seq 1 30); do
	nc -z -w 1 127.0.0.1 5173 && break
	if [[ "$attempt" == 30 ]]; then
		echo "deploy: port 127.0.0.1:5173 is not reachable" >&2
		exit 1
	fi
	sleep 1
done

pm2 status
echo "deploy: complete ($new_app live)"
