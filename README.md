# SmokeMTR

SmokePing-style latency monitoring with a route trace alongside every probe run. See when latency or packet loss changed, then inspect the route at that moment.

SmokeMTR reads SmokePing configs and keeps its smoke graphs, median and loss colours. One static Go binary handles scheduling, ICMP pings, SQLite storage and the web UI; scheduled traces use `mtr` for hop addresses, names and AS numbers.

Monitoring, traces, route changes and long-range graphs work. Not implemented yet: DNS and TCP probes, alerts and remote probes.

## What it shows

- **Status overview:** current latency and loss, 30-hour sparklines, current AS path and recent route changes, grouped by target.
- **Latency history:** 3-hour and 30-hour graphs from raw samples, plus 10-day and 360-day graphs from hourly and daily rollups.
- **Load times:** HTTP(S) targets with connect, TLS, first byte and body as stacked areas.
- **Comparison:** several targets in one graph, for example a host over IPv4 and IPv6, by total time or by phase.
- **Traces through time:** hover a graph to see the stored trace for that point. Click to pin it, use ←/→ to step through time and Esc to release it.
- **Route changes:** coloured AS-path ribbons and a change table distinguish AS-path changes from new router addresses, accounting for known ECMP alternatives.
- **Small pages:** server-rendered HTML, plain CSS and vanilla JavaScript drawing on canvas. Navigation and the status overview work without JavaScript. No external fonts, scripts or services are loaded by pages; light and dark themes follow the system setting.

## Screenshots

Both screenshots show the running app with generated demo data, not live measurements.

**Status overview** — latency, loss and routing across configured targets.

![SmokeMTR status overview in the light theme, showing grouped targets with latency, packet loss, sparklines and current AS paths](docs/images/status-light.png)

**Target detail** — smoke graphs and AS-path ribbons, with the stored trace shown on hover.

![SmokeMTR target page in the dark theme, showing latency history, route ribbons and a trace popup with hop names, AS numbers, loss and timings](docs/images/target-dark.png)

## Try the demo

With Podman running, build the image and start the demo from this checkout:

```sh
./dev.sh build
./dev.sh demo
```

Open <http://127.0.0.1:8080>. The first start generates history in the background; give the graphs a few seconds to fill. Stop the demo with Ctrl+C.

The demo sends no probes and does not read your monitoring config. It uses its own `demo.db`, separate from live data. Its targets include outages, heavy loss and changing routes for exploring the UI.

If Go 1.26 or newer is installed, you can also run the demo directly:

```sh
mkdir -p /tmp/smokemtr-demo
CGO_ENABLED=0 go build -o smokemtr ./cmd/smokemtr
./smokemtr serve -demo -data /tmp/smokemtr-demo -listen 127.0.0.1:8080
```

## Installation

SmokeMTR runs as one container on Linux. The image is `ghcr.io/lucron/smokemtr`, for amd64 and arm64: `latest` is the newest release, `0.1.1` a fixed one. [`examples/`](examples) has a config and files for Podman and Docker.

### Podman (Quadlet)

A systemd service, set up as root:

```sh
git clone https://github.com/lucron/smokemtr.git && cd smokemtr
mkdir -p /etc/smokemtr /var/lib/smokemtr
chown 1000:1000 /var/lib/smokemtr
cp examples/config/config /etc/smokemtr/config
cp examples/quadlet/smokemtr.* /etc/containers/systemd/
systemctl daemon-reload
systemctl start smokemtr
```

The service starts at boot. Put your targets into `/etc/smokemtr/config` and apply changes with `systemctl restart smokemtr`. Update with `podman pull ghcr.io/lucron/smokemtr:latest` and a restart.

### Docker Compose

```sh
git clone https://github.com/lucron/smokemtr.git
mkdir -p smokemtr-docker/config && cd smokemtr-docker
cp ../smokemtr/examples/compose/compose.yaml .
cp ../smokemtr/examples/config/config config/
docker compose up -d
```

Put your targets into `config/config` and apply changes with `docker compose restart`. Update with `docker compose pull && docker compose up -d`.

### After the start

Open <http://127.0.0.1:8080>. The first values appear within 5 minutes.

- **Check the config:** `podman exec smokemtr /smokemtr check-config` (or `docker exec`) prints warnings and the target tree.
- **Log:** `podman logs smokemtr` or `docker logs smokemtr`.
- **Access from other machines:** the examples listen on 127.0.0.1 only. SmokeMTR has no login and speaks plain HTTP, so put a reverse proxy in front. Everyone who can open the site sees your targets and the routers on the way to them.
- **Database:** it is migrated at the first start of a new version.
- **Build it yourself:** `podman build -t smokemtr .` in the checkout.

## Live monitoring

Live probes require Linux. `serve -config <file-or-directory> -data <directory>` reads a SmokePing config and stores measurements in `smokemtr.db`. Config changes take effect on restart.

- `FPing` and `FPing6` use the built-in ICMP pinger. `Curl` measures the load time of a URL (`urlformat`) and its phases: connect, TLS, first byte, body. DNS and TCP probes are not implemented yet; their targets remain visible as unsupported.
- Pings use unprivileged ICMP sockets and require a suitable `net.ipv4.ping_group_range` setting.
- Traces are opt-in through the `trace` setting and an `MTR` probe. They require `mtr` and `NET_RAW`; the container image includes `mtr`. See the [configuration extensions](docs/design.md#config).
- Visitors can only read stored measurements. There are no public measurement or administration endpoints; TLS and access control belong to the reverse proxy.

SmokePing configuration compatibility is one-way: SmokeMTR reads existing configs, while its `trace` and `MTR` extensions are specific to SmokeMTR. Unknown sections, probes and keys produce warnings. SmokePing database files are not imported. Alerts and remote probes are still planned.

## Development

The development helpers run Go and the checks in containers, so only Podman is required on the host.

```sh
./dev.sh check    # formatting, module checks, vet, tests, vulnerabilities and secret scanning
./dev.sh build    # build the application image
./dev.sh demo     # generated data, no measurements; default port 8080
./dev.sh demo 8081
./dev.sh run      # real measurements using SMOKEMTR_DEV_CONFIG or examples/config
```

`demo` and `run` serve `web/` from disk: template, CSS and JavaScript edits need only a browser reload. Go changes require a rebuild. Release builds embed the web assets.

## Documentation

- [Design](docs/design.md): architecture, configuration, storage, route classification and the JSON API.
- [Ideas](docs/ideas.md): possible extensions.
- [Examples](examples): config, Quadlet units and a Compose file.
- [UI mock](mock/index.html): the original self-contained visual reference, with generated data.
- [Agent instructions](AGENTS.md): repository conventions and checks.

## License

[GPL-3.0](LICENSE)
