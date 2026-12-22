#!/bin/sh
# Development helper. Needs only Podman on the host; Go runs in a container.
#
#   ./dev.sh check                     gofmt, go.mod, vet, tests, govulncheck, module allowlist, gitleaks
#   ./dev.sh build                     build the image localhost/smokemtr:<version> (also tagged :dev)
#   ./dev.sh run [port]                run :dev on 127.0.0.1:<port> (default 8080), web/ served from disk,
#                                      measuring $SMOKEMTR_DEV_CONFIG (default: examples/config)
#   ./dev.sh demo [port]               like run, with generated demo data (serve -demo); the
#                                      database lives in the cache directory, not in a stack
#   ./dev.sh deploy                    check, build, tag the image :current, restart the systemd units
#                                      $SMOKEMTR_UNITS (default: smokemtr), health check; on failure
#                                      back to the previous image
#   ./dev.sh screenshot URL|FILE [WxH] [dark]
#                                      headless Chrome screenshot, saved outside the repository
#   ./dev.sh go <args>                 any go command, e.g. ./dev.sh go test ./internal/web
#   ./dev.sh version                   version string used for builds (git describe)
set -eu
cd "$(dirname "$0")"

GO_IMAGE=docker.io/library/golang:1.26-alpine
GITLEAKS_IMAGE=ghcr.io/gitleaks/gitleaks:v8.30.1
CHROME_IMAGE=docker.io/zenika/alpine-chrome:latest
IMAGE=localhost/smokemtr
CACHE=${SMOKEMTR_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/smokemtr}
# Settings of this machine (SMOKEMTR_UNITS, SMOKEMTR_DEV_CONFIG), not in Git.
[ ! -f dev.local.sh ] || . ./dev.local.sh
# The systemd units (Quadlet) that run $IMAGE:current. Each unit's container
# has the unit's name.
UNITS=${SMOKEMTR_UNITS:-smokemtr}

version() { git describe --tags --always --dirty 2>/dev/null || echo dev; }

# Run a command in the Go image with the repository at /src and persistent caches.
gorun() {
	mkdir -p "$CACHE/gomod" "$CACHE/gobuild"
	podman run --rm -v "$PWD":/src:z -w /src \
		-v "$CACHE/gomod":/go/pkg/mod:z -v "$CACHE/gobuild":/root/.cache/go-build:z \
		${GOVULNCHECK:+-e GOVULNCHECK} "$GO_IMAGE" "$@"
}

check() {
	gorun sh scripts/check.sh
	echo "== gitleaks (commits, then working tree incl. uncommitted files)"
	podman run --rm -v "$PWD":/repo:ro,z "$GITLEAKS_IMAGE" \
		git --no-banner --no-color --redact --exit-code 1 /repo
	podman run --rm -v "$PWD":/repo:ro,z "$GITLEAKS_IMAGE" \
		dir --no-banner --no-color --redact --exit-code 1 /repo
}

build() {
	v=$(version)
	podman build --pull=newer --build-arg VERSION="$v" -t "$IMAGE:$v" -t "$IMAGE:dev" .
	echo "built $IMAGE:$v"
}

# A restart of a Quadlet unit creates its container anew from $IMAGE:current.
# shellcheck disable=SC2086
restart() { systemctl restart $UNITS; }

healthy() {
	i=0
	while [ $i -lt 15 ]; do
		sleep 2
		ok=1
		for c in $UNITS; do
			podman healthcheck run "$c" >/dev/null 2>&1 || ok=0
		done
		[ $ok = 1 ] && return 0
		i=$((i + 1))
	done
	return 1
}

# The units run $IMAGE:current; the image it replaces is kept as :previous.
deploy() {
	check
	build
	v=$(version)
	podman image exists "$IMAGE:current" && podman tag "$IMAGE:current" "$IMAGE:previous"
	podman tag "$IMAGE:$v" "$IMAGE:current"
	restart
	if healthy; then
		echo "deployed $v"
		return 0
	fi
	echo "deploy of $v failed the health check" >&2
	for c in $UNITS; do podman logs --tail 20 "$c" >&2 || true; done
	if podman image exists "$IMAGE:previous"; then
		podman tag "$IMAGE:previous" "$IMAGE:current"
		restart
		healthy && echo "rolled back to the previous image" >&2 || echo "rollback is unhealthy too" >&2
	fi
	exit 1
}

run() {
	port=${1:-8080}
	data="$CACHE/live-data"
	mkdir -p "$data" && chmod 777 "$data"   # the image runs as UID 1000
	cfg=${SMOKEMTR_DEV_CONFIG:+$SMOKEMTR_DEV_CONFIG:/config:ro}
	exec podman run --rm --init --name smokemtr-dev -p "127.0.0.1:$port:8080" \
		--cap-drop ALL --cap-add NET_RAW \
		--sysctl net.ipv4.ping_group_range="0 2147483647" \
		-v "$PWD/web":/web:ro,z -e SMOKEMTR_WEB_DIR=/web -v "$data":/data:z \
		-v "${cfg:-$PWD/examples/config:/config:ro,z}" "$IMAGE:dev"
}

demo() {
	port=${1:-8080}
	data="$CACHE/demo-data"
	mkdir -p "$data" && chmod 777 "$data"   # the image runs as UID 1000
	exec podman run --rm --name smokemtr-demo -p "127.0.0.1:$port:8080" \
		-v "$PWD/web":/web:ro,z -e SMOKEMTR_WEB_DIR=/web -v "$data":/data:z \
		"$IMAGE:dev" serve -demo
}

screenshot() {
	[ $# -ge 1 ] || { echo "usage: dev.sh screenshot URL|FILE [WxH] [dark]" >&2; exit 2; }
	url=$1 size=${2:-1280x1000} scheme=${3:-light}
	out="$CACHE/screenshots"
	mkdir -p "$out" && chmod 777 "$out"   # Chrome runs as an unprivileged user
	name="$(date +%Y%m%d-%H%M%S-%N)-$size-$scheme.png"
	mount=""
	case $url in
	http://* | https://*) ;;
	*) # file in this repository, keeping any #fragment
		file=${url%%#*} frag=${url#"$file"}
		[ -f "$file" ] || { echo "no such file: $file" >&2; exit 2; }
		mount="-v $PWD:/repo:ro,z" url="file:///repo/$file$frag" ;;
	esac
	dark=""
	[ "$scheme" = dark ] && dark="--force-dark-mode --blink-settings=preferredColorScheme=0"
	# shellcheck disable=SC2086
	podman run --rm --network host -v "$out":/out:z $mount "$CHROME_IMAGE" \
		--no-sandbox --headless --disable-gpu --hide-scrollbars --virtual-time-budget=3000 \
		--window-size="$(echo "$size" | tr x ,)" $dark --screenshot="/out/$name" "$url" >/dev/null 2>&1
	echo "$out/$name"
}

cmd=${1:-}
[ $# -gt 0 ] && shift
case $cmd in
check) check ;;
build) build ;;
run) run "$@" ;;
demo) demo "$@" ;;
deploy) deploy ;;
screenshot) screenshot "$@" ;;
go) gorun go "$@" ;;
version) version ;;
*) sed -n '2,18s/^# \{0,1\}//p' "$0" >&2; exit 2 ;;
esac
