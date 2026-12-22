# Agent notes

Instructions for agents working on SmokeMTR. What and why: [docs/design.md](docs/design.md). Overview: [README.md](README.md).

## Status

The database schema changes only with migrations that keep the data. What is not implemented yet: `docs/design.md`, "Later", and `docs/ideas.md`. Start such work only when the user asks. Update `docs/design.md` when a decision changes, in the same commit as the change.

## Principles

Simplicity and low weight are the point of this project, as with SmokePing. When in doubt, choose the smaller solution.

- **One static Go binary** (`CGO_ENABLED=0`): scheduler, probes, storage, HTTP server, embedded web assets. One exception: the scheduled traces run the real `mtr` (`mtr -j -z -b`), and hop names and ASNs come from mtr's own resolution; do not add separate DNS or ASN lookups. No other external binaries (`fping`, `traceroute`, `rrdtool`).
- **Dependencies:** standard library first. Allowed: `golang.org/x/net`, `golang.org/x/sys`, `modernc.org/sqlite`, later `github.com/miekg/dns`. Any other module, including indirect ones, needs a reason in the commit body, a line in `docs/dependencies.txt` (enforced by `./dev.sh check`) and a row in the design's dependency table. No web frameworks, ORMs, logging or config libraries.
- **Front end:** server-rendered `html/template`, plain CSS, vanilla JS drawing on canvas. No npm, no bundler, no framework, no chart library. Navigation must work without JavaScript; graphs may need it. No inline scripts, styles or event handlers: the Content Security Policy (`internal/web`) allows only files from the server.
- **Stable seam:** the pages' scripts get data only through the JSON API (`docs/design.md`, "API"), so UI changes do not touch probes or storage, and the other way round.
- **No external requests** from pages: no CDNs, web fonts, analytics or remote icons.
- **Budget:** app shell ≤ 30 KB gzipped per page, series JSON ≤ 20 KB gzipped per graph, target page first render < 200 ms on the LAN. Report sizes in the commit body when the UI changes.

## SmokePing compatibility

- Existing SmokePing config files must keep parsing (one way: SmokeMTR reads SmokePing configs; SmokePing need not read SmokeMTR's). Unknown sections, probes and keys produce warnings, never a refusal to start.
- Keep SmokePing's semantics where they exist: `step`, `pings`, variable inheritance, median, loss colours, smoke from sorted samples.
- New keys (`trace`, the `MTR` probe and its options) are documented in `docs/design.md` until a separate config reference exists.
- Reference config for tests: `testdata/config`, a complete SmokePing configuration.

## Measurement rules

- Pings run without capabilities (unprivileged ICMP sockets, `ping_group_range`). mtr needs `NET_RAW`, the only capability of the container. For a trace by hand, run mtr itself in the container.
- Ping and trace of a step share the step timestamp.
- Be polite: spread targets over the step, cap concurrency, never probe faster than configured.

## Layout

Planned parts are marked with `*`.

```
cmd/smokemtr/        main, subcommands (serve, healthcheck, version, check-config, ping)
internal/config/     SmokePing config parser
internal/probe/      ping (ICMP echo), HTTP requests; * dns, tcp probes
internal/sched/      scheduler: one run per target and step, offsets, concurrency limit
internal/mtr/        runs mtr for the scheduled traces and parses its JSON
internal/store/      SQLite schema and migrations, path encoding and deduplication, rollups
internal/demo/       demo targets and data generator (serve -demo)
internal/web/        HTTP handlers, security headers, JSON API
web/                 templates/ and static/, embedded into the binary (package web)
scripts/             check.sh (all checks), check-deps.sh (module allowlist)
dev.sh               development helper: check, build, run, screenshot, go
mock/                static UI mocks (generated data), kept as visual reference, not served: index.html, heatmap.html (hop heatmap, not implemented yet)
docs/                design, ideas, dependencies.txt (module allowlist)
examples/            config, Quadlet units and Compose file for a new installation
.github/workflows/   CI: checks, Compose test, release image
testdata/            a complete SmokePing config
```

Development needs only Podman on the host. `./dev.sh run` serves `web/` from disk (`SMOKEMTR_WEB_DIR`), so template and CSS changes need only a browser reload; it measures for real, with `SMOKEMTR_DEV_CONFIG` (default `examples/config`) and a database in the cache directory. `./dev.sh demo` does the same with generated data (`serve -demo`) and sends no packets.

Demo data and live data never mix: keep the safeguards in the design's "Demo mode" (own file, mode in the database, insert-only generator, flag only) and do not add a way around them, such as an environment variable for `-demo` or a flag that points it at an arbitrary database.

## Checks

- `./dev.sh check` must pass before every commit: gofmt, `go mod tidy -diff`, `go mod verify`, `go vet`, `go test`, govulncheck, the module allowlist, and gitleaks over commits and the working tree. Tool versions are pinned in `dev.sh` and `scripts/check.sh`; update them deliberately. Parser tests use real SmokePing configs; probe and tracer logic is tested against fake sockets, not the network.
- UI changes: check desktop (1280 px) and phone (390 px) width, light and dark scheme, and the size budget. Screenshots: `./dev.sh screenshot http://127.0.0.1:8080/ 390x900 dark` (or a repository file such as `mock/index.html#/ISP`); they are saved under `~/.cache/smokemtr/screenshots`, never in the repository.
- Keep `mock/index.html` working: it is a single self-contained file without external requests. Change it when the intended UI changes.

## Git

- Repository: <https://github.com/lucron/smokemtr>. It is public: nothing private goes into files, commit messages or test data. Use documentation addresses (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `2001:db8::/32`), names under `.example` and private AS numbers (64496–64511, 64512–65534) for networks, and no server names, paths or addresses of an instance.
- One commit per change. Messages: Conventional Commits, `type(scope): summary`, imperative, lower case, no final full stop. Types: `feat`, `fix`, `chore`, `refactor`, `docs`, `test`. Scope is the area (`config`, `trace`, `store`, `web`, `mock`, `design`). The body says why and what was checked.
- Never commit secrets, databases or binaries. Screenshots only for the README, from demo mode.
- English for code, comments, docs and commits.

## Deployment

- `examples/` holds a config, Quadlet units and a Compose file for a new installation; the README describes them. Keep them working when flags, mounts or capabilities change. CI starts the Compose example.
- **Release:** tag a commit on `main` whose checks passed (`git tag -a v0.1.1 -m v0.1.1`, push the tag). CI then publishes `ghcr.io/lucron/smokemtr` as `0.1.1`, `0.1` and `latest` for amd64 and arm64.
- `./dev.sh deploy`: checks, builds `localhost/smokemtr:<version>`, tags it `:current`, restarts the units in `SMOKEMTR_UNITS` (default `smokemtr`) and runs their health checks; on failure it goes back to `:previous`. Deploy committed code, so the version in the page footer is a real commit (a `-dirty` version means uncommitted changes).
- Settings of one machine (`SMOKEMTR_UNITS`, `SMOKEMTR_DEV_CONFIG`) go into `dev.local.sh`, which `dev.sh` reads and Git ignores.
- With `SMOKEMTR_WEB_DIR` set, an instance serves templates and static files from a checkout, and edits there are live at once. Templates that need data the running binary does not provide yet answer 500 until the next deploy.

## Public exposure

An instance may be reachable from the internet. Therefore:

- **No visitor can trigger a measurement.** Probes and traces run only from the config; no endpoint takes a host to probe. Otherwise the site becomes a free ping/traceroute service for attacks on third parties.
- **No write or admin endpoints** on the public listener. If configuration over the web is ever wanted, it needs its own listener.
- **Bounded cost per request:** long ranges come from rollups, responses have size limits, and nothing scales with a user-supplied number without a cap.
- **Data shown is public:** targets, latency and hop addresses (including the ISP's internal routers) are visible to everyone who can open the site. Hiding private or LAN hops in public views is a later option; keep it possible.
