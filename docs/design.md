# SmokeMTR design

This document describes the implementation and the decisions behind it. The UI mock is `mock/index.html`.

## Goal

A SmokePing-like latency monitor that also traces the route on every probe run. Hovering a point in a latency graph shows the hops at that moment, and route changes are visible next to the latency they caused.

What to keep from SmokePing: the "smoke" graphs, its config format and its simplicity. A single process with few dependencies that loads instantly.

What not to keep: Perl, RRDtool, CGI, `fping`, server-rendered graph images. `mtr` itself is kept for the traces (the one external program): its hop names and ASNs are what the UI shows.

## Overview

```
config (SmokePing format) ──► scheduler ──► ping or HTTP probe ─┐
                                        └─► trace probe ────────┴─► SQLite ──► HTTP server ──► browser (canvas)
```

One static Go binary (`CGO_ENABLED=0`) contains the scheduler, probes, storage, the HTTP server and the embedded web assets.

## Measurement

Every `step` (default 300 s) each target gets two measurements under the **same step timestamp**:

1. **Ping run:** `pings` (default 20) echo requests. Store the sorted RTTs, the loss and the median, exactly what SmokePing stores. Graphs stay comparable with SmokePing.
2. **Trace run:** the `mtr` binary, `mtr -j -z -b -c <cycles> -m <maxhops> --gracetime 2 -4|-6` (ICMP) to the address the ping used, with a hard limit of cycles · 1 s + 10 s (mtr finishes its lookups before printing; 10-cycle runs took 12–14.4 s in production). Per hop from its JSON: the address and reverse DNS name (`host`, "name (address)" or the address alone), the ASN (`AS<n>`, `AS???` for none), probes and loss, best, avg, worst. mtr reports one address per hop.

A target of the `Curl` probe gets an **HTTP run** in place of the ping run ("HTTP runs" below); its trace is the same.

Ping and trace stay separate. The destination's RTT could come from the trace, but separate pings keep the latency series identical to SmokePing's and let the trace use fewer cycles.

### HTTP runs

Ping shows how far away a server is, not how fast it answers: behind a CDN the ping ends at the nearest edge. SmokePing's `Curl` probe graphs the total time of a request; SmokeMTR also keeps its phases.

- A run is `pings` GET requests, 1 s apart from start to start, one after the other: a request that takes longer than 1 s delays the next. Each uses a **new connection** and no TLS session resumption, so every one includes connect and handshake. It connects to the address resolved for the step (the one the trace goes to), with the URL's host as SNI, certificate name and `Host`, and the URL's port. The certificate is verified against the system roots.
- **Phases:** `connect` (TCP), `TLS` (handshake; 0 for `http`), `wait` (from writing the request to the first byte of the answer) and `body` (from there until the body, or its first 64 KiB, is read). Times are rounded to µs; the total of a request, which is its sample, is the sum of its rounded phases. DNS lookup time and response size are not recorded.
- **Loss:** a request that fails in any way (connect, certificate, timeout, headers over 64 KiB, a body the server cuts short) or is answered with a status of 500 or above. Other statuses are answers, 4xx included: the server replied. **Redirects are not followed:** the 3xx is the answer, so a graph always shows one server.
- **HTTP/1.1 only** (ALPN `http/1.1`), written by hand on `net` and `crypto/tls` rather than with `http.Transport`: one request per connection, exact phase boundaries, and only the standard library.
- The `User-Agent` says who is asking (`SmokeMTR (+https://github.com/lucron/smokemtr)` unless `agent` is set). Sites with bot protection may answer it with 403 or 503; check a target before trusting its graph.

### Sockets and privileges

- ICMP echo uses unprivileged ICMP datagram sockets (`SOCK_DGRAM`, `IPPROTO_ICMP`/`ICMPV6`). The container sets `net.ipv4.ping_group_range`. No `NET_RAW`. One socket per run: the kernel sets the echo id and delivers only that socket's replies, so concurrent runs cannot mix; a random payload token is checked as well. Defaults as fping under SmokePing: requests 1 s apart, and a reply more than 1 s after its request counts as lost. `FPing` pings the first IPv4 address of the host, `FPing6` the first IPv6 address. `smokemtr ping [-6] [-c n] [-i interval] [-W timeout] <host>` runs one ping run by hand.
- **mtr** needs `NET_RAW` (its `mtr-packet` helper opens raw sockets; it cannot use ping sockets). The container keeps UID 1000 and gets `NET_RAW` as its only capability, which Podman passes on as an ambient capability. mtr has no Paris mode for ICMP, so under ECMP load balancing the stored route varies between runs (seen on Telia's backbone); change detection has to live with it. A trace by hand: `podman exec smokemtr mtr -z -b <host>`. mtr leaves helper processes (its DNS child, `mtr-packet`) to be reaped by PID 1, so the container runs an init (`init: true`); without one they pile up as zombies and hit the pids limit within hours.

### Enrichment

Hop names and ASNs come from mtr (`-b` reverse DNS, `-z` origin AS through Team Cymru's DNS, as mtr does it); SmokeMTR makes no lookups of its own. mtr gives AS numbers, not AS names.

- **Storage (schema v3):** `addrs (addr BLOB PRIMARY KEY, name TEXT, asn INTEGER, seen INTEGER)`, `''` and `0` for none: what the latest trace through an address reported for it, updated with every stored trace; an empty name or AS 0 keeps the one already known, so that one lookup mtr could not finish does not erase it. Names are per address, not per path: history shows the latest names, which rarely change, and a path's identity stays its addresses.
- Lookups happen only inside the scheduled mtr runs; a visitor never causes one (AGENTS.md, "Public exposure").

### Load

About 80 targets with 10 cycles × ~15 hops per 5 min is roughly 25–30 packets/s, plus 20 pings per target. An HTTP request is a full TCP and TLS setup at someone else's server: use fewer per step (`pings = 5` in the `Curl` probe) and only for targets where the load time is of interest. The scheduler spreads targets over the step (like SmokePing's `offset`) and limits concurrency. Resolving a target gets at most `step / 20`; a timeout stores full ping loss and skips the trace, while shutdown stores no partial run.

### Scheduler

`serve` loads the config (`-config`, default `/config`), opens `smokemtr.db` in the data directory and measures every `FPing`, `FPing6` and `Curl` target once per step; targets of other probe types (DNS, TCPPing) are listed but not measured until their probes exist. Config changes take effect on restart.

- **One job per target and step:** resolve the host once, ping the address (or send the HTTP requests to it), then, if the target has a trace probe, trace the same address; ping and trace are stored under the same step timestamp. The trace takes `cycles` and `maxhops` from its MTR probe; a `protocol` other than `icmp` or a bad value is a warning at start, and the target is then pinged without traces.

- **Step timestamp:** a run belongs to the step `floor(t / step) · step` (Unix time) and is stored under it, as SmokePing does.
- **Offset:** each target starts at a fixed point in the step, from a hash of its tree path, in the part of the step that leaves room for a whole job (ping `(pings − 1) · 1 s + 1 s`, trace `cycles · 1 s` + 2 s grace time + 2 s margin (`mtr.Options.Duration`, also the trace's hard time limit), plus a twentieth of the step for resolving). The load is spread evenly and stays the same across restarts. An HTTP run takes at most `(pings − 1) · max(1 s, timeout) + timeout` in place of the ping's time; a `Curl` target whose longest job does not fit in its step (20 requests of 10 s in a 60-s step) could never start, so it is logged at start and not measured.
- **Restart:** a step with a stored run is not measured again. If the offset has passed, the run starts at once if it still ends within the step, otherwise in the next step.
- **Concurrency:** at most `-concurrency` jobs at once (default 16; about 70 targets need about 7 on average with traces). A run that cannot start in time for its step is skipped and logged.
- **Resolving:** host names go through the container's resolver (Podman's DNS, forwarding to the host's), not a public one: CDNs choose their server by the resolver, and the local one is what the devices in the same network use. Through a public resolver such as `8.8.8.8` some targets can show a different latency ([ideas.md](ideas.md), "Latency by DNS resolver").
- **Failures:** a host that does not resolve is stored as a full loss (it is unreachable for everyone), without a trace; a fault of SmokeMTR itself (socket, options) is logged and leaves a gap. An HTTP run with failed requests is logged with the first error, the last status and the number lost. A trace that does not reach the destination is stored (`reached` 0); a failed trace leaves the step's ping stored. A run cut short by shutdown is not stored.

## Config

SmokePing's format, read as-is:

- `*** Section ***`, `+`/`++`/`+++` target tree, `key = value`, `\` line continuation, `@include`.
- Variable inheritance down the target tree.
- Sections used: `General`, `Database` (`step`, `pings`), `Probes`, `Targets` (`menu`, `title`, `host`, `probe`, `remark`). `Presentation` is ignored; `Alerts` and `Slaves` come later.
- Parsed by `internal/config`; `smokemtr check-config` prints the warnings and the target tree. Lines: `#` starts a comment only as the first character of a line, `\` continues a line, `+name` needs no space, `@include` is textual (absolute paths start at the root of the config file system). Table rows (`AVERAGE 0.5 12 4320`, `"Last 3 Hours" 3h`) are kept raw in `Database` and `Presentation`.
- Every target variable is inherited except `menu`, `title`, `remark`, `host` and `hide`. `pings`: target, else probe, else `Database`; `step`: probe, else `Database`. `++` below a probe defines a derived probe of the same type that inherits its variables. A `host` starting with `/` is a multi-host graph of other targets, not a measurement.
- `FPing`/`FPing6` map to the native pinger; `binary` and other tool options are ignored. `DNS` and `TCPPing` are recognised but not implemented: they keep parsing, and live pages and `/api/tree` mark their targets unsupported. Demo mode generates data for them. Unknown sections, probes and keys produce a warning, not an error.
- `Curl` is the native HTTP probe ("HTTP runs"). Its variables are set on the probe or the target, the target winning, as in SmokePing; other options of SmokePing's probe, such as `binary`, are ignored. `check-config` shows each target's URL and, if so, `ipv6`. A URL that is not `http` or `https` with a host, or a bad `timeout`, is a warning and leaves the target unsupported.

| Variable | Meaning | Default |
| --- | --- | --- |
| `urlformat` | the URL; `%host%` is the target's `host` (an IPv6 address gets brackets) | `http://%host%/` |
| `timeout` | seconds per request, all phases together, 1 to 3600 | `10` |
| `agent` | the `User-Agent` | SmokeMTR's |
| `extraargs` | only `-4`/`--ipv4` and `-6`/`--ipv6` (IPv4 is the default, like `FPing`); anything else is ignored with a warning | |

Extensions, inherited like any variable:

```
*** Probes ***
+ MTR
cycles = 10
maxhops = 30

*** Targets ***
trace = MTR          # default for the whole tree
+ DNSProbes
trace = none         # no traces for this subtree
```

An existing SmokePing config works unchanged for the implemented probes: traces run only where `trace` names an `MTR` probe. Compatibility goes one way: SmokeMTR reads SmokePing configs, but its own config may use the extensions, which SmokePing rejects (`Config::Grammar` refuses the unknown variable `trace`, and an `MTR` probe fails to load). So an instance that uses the extensions needs its own config, for example started as a copy of SmokePing's.

## Storage

SQLite via `modernc.org/sqlite` (pure Go), WAL mode. A dedicated time-series engine is not worth it: there is no mature embedded one, and traces are records, not numbers.

```sql
meta       (key, value)                             -- mode: live | demo, set at creation
targets    (id, key UNIQUE, host, ...)              -- key = tree path, e.g. ISP/decix

pings      (target_id, ts, loss, median_us, samples BLOB,   -- sorted RTTs or request totals, uint32 µs
            http BLOB)                                      -- HTTP runs only (v5)
           PRIMARY KEY (target_id, ts) WITHOUT ROWID

paths      (id, hash BLOB UNIQUE, hops BLOB)        -- per TTL: set of responding addresses (v2)
traces     (target_id, ts, path_id, reached, hopstats BLOB)  -- per hop: probes, replies, best, avg, worst (v2)
           PRIMARY KEY (target_id, ts) WITHOUT ROWID

path_spans (target_id, path_id, first_ts, last_ts)  -- route history, never thinned (v2)
           PRIMARY KEY (target_id, first_ts) WITHOUT ROWID

addrs      (addr BLOB PRIMARY KEY, name, asn, seen)          -- reverse DNS name and origin AS per hop address, from mtr (v3)

rollups    (target_id, res, ts, runs, sent, loss, median_us, quantiles BLOB,
            path_mix BLOB, path_id, hopstats BLOB,    -- 1-h and 1-d buckets (v4)
            phases BLOB)                              -- HTTP phase medians (v5)
           PRIMARY KEY (target_id, res, ts) WITHOUT ROWID
```

- **`pings.http`** (schema v5): `NULL` for ping runs. For HTTP runs, little-endian: the status of the last answer (uint16, 0 if none), the TLS version of the last handshake (uint16, the protocol's number, e.g. `0x0304`; 0 if none), then the four phases in order, each as one uint32 µs per successful request (as many as `samples` holds), each phase sorted on its own.
- Paths are deduplicated: one row per distinct hop sequence, each trace stores only ~150 B of hop statistics.
- **`paths.hops`** (schema v2): the canonical encoding of a path, which is also what is hashed. A byte with the number of hops, then per TTL from 1: a flag string (a length byte, then ASCII; always empty now, since mtr reports no unreachable flags; old paths with a flag still decode), a byte with the number of addresses, and each address as a length byte (4 or 16) and its bytes, sorted bytewise; IPv4 is always 4 bytes. A hop that never answered has no addresses. `paths.hash` is the first 16 bytes of SHA-256 over `hops`. At most 64 hops and 16 addresses per hop.
- **`traces.hopstats`** (schema v2): per hop of the path, in TTL order, five unsigned varints: probes sent, replies, best, avg and worst RTT in µs (0 without replies). `reached` is 1 if the destination answered. Per-address counts and raw cycles are not kept: summaries are about a tenth of the size and are what the tooltip shows.
- **`path_spans`:** when a target's trace is stored with the same path as its previous stored trace, that span's `last_ts` moves to the new step; otherwise a new span starts. Gaps without a trace do not end a span.

### Rollups and retention

Graphs longer than 30 h draw buckets instead of runs: 1 h for the 10-d graph (240 points), 1 d for the 360-d graph (360 points), as in the mock. Retention, comparable to SmokePing's RRAs: ping runs and traces 30 days, 1-h rollups 400 days, 1-d rollups forever; `paths`, `path_spans` and `addrs` forever (they are small: 0.5 MB after three days of 69 targets).

- **Buckets** are aligned to UTC: `res` is 3600 or 86400, `ts = floor(t / res) · res`, and a bucket holds the runs and traces with `ts ≤ step ts < ts + res`. A bucket without any ping run has no row.
- **Ping part:** `runs` ping runs, `sent` pings, `loss` of them lost (sums over the runs). The received samples of all runs are pooled and sorted; `median_us` is the pooled median (the sample at index `n/2`, `NULL` without samples). `quantiles` (uint32 µs, little-endian, like `pings.samples`) are `k = round(received / runs)` values of the pool, the average number of received pings per run: value `q` (0 ≤ q < k) is the sample at index `min(n − 1, floor((2q + 1) · n / (2k)))`. A bucket thus looks like one run of `round(sent / runs)` pings of which `round(sent / runs) − k` were lost, and the graph draws its quantiles as smoke with the same loss colour as a run. Its median line, tooltip and legend use the exact pooled median, independently of the quantiles; even a bucket whose received count rounds to `k = 0` can have a median. Only a bucket in which every ping was lost is a red column.
- **HTTP part** (schema v5): the totals of the requests are the samples, so all of the above applies to them. `phases` holds four uint32 µs, the median of each phase (the sample at index `n/2`) over the pooled successful requests of the bucket; `NULL` without any. The four medians need not add up to the median of the totals.
- **Trace part:** `path_mix` lists the paths of the bucket's traces with how many traces had each, as unsigned varints: the number of entries, then per entry the path id and the count, most traces first, ties by lower path id. `path_id` is the first entry, the dominant path, and `hopstats` aggregates its traces in the format of `traces.hopstats`: per hop the sums of probes sent and replies, the lowest best, the reply-weighted mean of avg (rounded) and the highest worst. A bucket without traces has an empty `path_mix` and `NULL` `path_id` and `hopstats`. The AS path mix of the ribbon is formed when reading, from the path ids and `addrs`, by the rules of "Path changes" (a path whose last hop answered has its own AS path), so the stored mix does not depend on them.
- **Rollup job:** in `serve` (live and demo), at start and then once per step. Per target and resolution it finds the latest stored bucket and adds every complete bucket after it that has runs, from raw data only (the 1-d buckets too, not from the 1-h ones); with no rollup yet it starts at the bucket of the target's first run. A bucket is complete when `now ≥ ts + res + margin`, the margin being the longest `step` of the config: the runs of a step end within that step. Rollups are inserted, never updated; a run stored after its bucket was rolled up (which the scheduler does not do) would not be counted. One transaction per target and resolution.
- **Expiry,** in the same job after the rollups: deletes ping runs and traces older than 30 days, but only those of buckets that both resolutions have rolled up (before the end of the target's latest 1-h and of its latest 1-d bucket), and 1-h rollups older than 400 days, in transactions of at most one day per target so that the scheduler's writes are not held up. Freed pages are reused; the file is not vacuumed.
- **Current bucket:** the open bucket at the end of a 10-d or 360-d graph is computed on request from the raw data by the same function (`store.Summarize`) and not stored.
- **Demo mode:** besides its 10 days of raw data, the generator writes 1-d rollups for the 350 days before them, computed by `store.Summarize` from runs and traces generated on the fly (not stored), once per target, when it has no rollup for the day before its raw data. A history day is computed from every third step (96 runs): every step took 45 s for the demo tree, every third about 15 s; every fourth (11 s) would always meet the same route of the flapping edge case, which changes every two steps. Insert-only like the rest of the generator. The rollup job starts only after this fill, since it must find a step's run and trace together.

Sizes, measured with 69 targets over 3 days: ping runs 1.3 MB/day, traces 0.6 MB/day, so about 60 MB of raw data at 30 days. A 1-h rollup row is about 200 B, about 130 MB for 69 targets over 400 days; 1-d rollups about 4 MB per year. Steady state about 200 MB.

### Demo mode

`serve -demo` serves the mock's targets (plus an `EdgeCases` group) with generated data instead of measuring. The tree is rendered as a SmokePing config and read by the real parser; the data comes from the mock's deterministic generator, ported to Go, and goes through the real store. Ten days are filled at start, then each new step as it is due. Targets with a trace get one per step as well, from the mock's routes (`hopsFor`, `hopStats`): documentation addresses for routers and named destinations (`192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`), private AS numbers (64500–64539), invented names, a silent hop, rate-limited loss and the usual route with two alternatives, stored with `AddTraces` (one transaction per target) so that ten days fill in seconds. It never sends a packet and never reads `/config`. A group of HTTP targets ("Website load times": three made-up sites over IPv4 and IPv6, five requests per step, no traces) gets generated phases, with one IPv6 target slower in TLS and wait in the evening, and three multi-host graphs compare targets.

Demo data must never reach a database with real measurements, nor appear as real:

- The demo database is `demo.db` in the data directory, the live one `smokemtr.db`. No flag points demo mode at another file.
- `meta.mode` is set when a database is created and never changes. `store.Open` refuses a database of the other mode, and the generator refuses a store not opened in demo mode.
- The generator only adds steps after a target's last stored run (pings and traces each after their own latest); it never updates or deletes, so a restart fills the gap and nothing else.
- Demo mode is set by the command-line flag only, never by an environment variable.

### Path changes

Router-level paths change constantly, so a change is defined by what is new, not by what differs from the previous step. Measured on live data (69 targets, about 220 traces each): ECMP load balancing gives AWS and Internet Archive a different router path on almost every trace, CDNs such as Telekom, CloudFront and Bunny alternate between 4–5 paths every step, and AWS us-east-1 even alternates between two AS paths (AS14618 and AS16509, 105 times). Comparing consecutive steps, even after merging silent hops, gave 150–220 "changes" per day for such targets; the rules below gave 3 AS-path and 29 IP-only changes in about 18 h over all targets, nearly all of them real reroutes (mostly in Telia's AS1299).

- **AS path** of a trace: the AS numbers of its responding hops in TTL order (from `addrs`, the latest known), AS 0 skipped, consecutive repeats collapsed. Only a trace that reached the destination and whose last hop answered has its own AS path (mtr sometimes reports a reached trace whose last hop is silent); one that did not keeps the previous trace's for display.
- **AS path change:** a reached trace whose AS path the target has not had in the 24 h before it. Alternating between known AS paths is ECMP, not a change.
- **IP-only change:** a trace without an AS path change with a responding hop address that the target's traces have not had in the 24 h before it, not counting hops without an AS number and hops in a destination AS (the AS of the last hop of any trace with its own AS path in the window and its 24-h lookback): routers inside the destination's network vary with load balancing and are not the route.
- **Warm-up:** a trace is only checked if the target has a trace from at least 6 h before it within the lookback; otherwise the first hours of a target, or after a long gap, would report its ECMP set being discovered (17 changes in the first 3 h of AWS us-west-1). Silent hops (`???`) never count, which also absorbs a home router's rate limiting at hop 1.
- A change lists its new hops (TTL, address, name, AS) and the AS paths before and after.
- **Ribbon colours** follow the AS path: each distinct AS path of the window gets a letter (A, B, …) by the number of steps it covers, most frequent first, and colours in that order; ECMP between AS paths shows as alternating colours. IP-only changes do not change the colour.

`path_spans` and the path ids stay as stored (exact router paths); the rules above are applied when reading, by `internal/route`, as pure functions over a target's traces and the `addrs` table, so they can change without a migration.

## Web UI

The mock (`mock/index.html`) shows the intended pages and behaviour.

- **Status page** (`/`): one table row per target with current median, loss, a 30-h sparkline, current AS path and route changes in the last 24 h, grouped by parent. Answers "is anything wrong" at a glance. Rendered entirely on the server, sparklines as inline SVG (72 buckets of the medians, red marks for buckets with only full losses), so it needs no script and no API request per target; targets are read 8 at a time from `RunSummaries` (no samples) and the route history. Route analysis reads only trace timestamps, path ids and reached flags, decoding each distinct path once. Each configured measured target has one cached history, shared with group and target pages and `/api/routes`; it refreshes when the newest trace timestamp changes or the step advances. Concurrent requests share the refresh. Address metadata learned from another target is reflected by the next step at the latest.
- **Group page:** one compact 30-h graph per target, like SmokePing's overview, with the target's current AS path.
- **Target page:** four graphs (3 h, 30 h, 10 d, 360 d), legends with median/loss stats, and a route-change table for the last 10 days (newest first, at most 50 rows), rendered on the server.
- **Graph:** canvas. Smoke from sorted samples, median coloured by loss (SmokePing's colours), full-loss steps as a red column. Under the plot a **route ribbon**: one colour per AS path (see "Path changes"), a dashed vertical line at an AS path change and a short tick on the ribbon at an IP-only change; rollup buckets show the AS path mix as stacked colours, by the letters of the 10-day route key (older AS paths get the letters after them); the 10-d graph keeps the change markers, the 360-d graph has none. The tooltip of a bucket shows its median, exact loss, the AS path mix with counts and the dominant path's hop table.
- **Multi-host graph** (`host = /Group/A /Group/B`): one median line per target, in the order of the references, without smoke or routes; its page has the four ranges, its group page the 30-h one. Targets with the same `host` share a colour and differ by line style (solid, dashed, dotted), so a host over IPv4 and IPv6 reads as a pair; from the ninth host on, lines are grey. The y axis starts at 0 unless all lines run far above it, and rare spikes are cut at the top (the tooltip has their value). A red mark at the bottom is a full loss, as opposed to a gap in the data. Below the graph a table lists the lines with their latest, average, lowest and highest median and the loss; pointing at a row highlights its line. A trace setting inherited by such a node has no effect. If any target is measured over HTTP, links above the graphs choose what the lines show: the total or one phase (`?metric=connect|tls|firstbyte|body`, on the target page only); pings have no phases and are left out then. The table adds the average of every phase, whatever the choice.
- **HTTP targets** (`Curl`): the total time is drawn like a ping's RTT, with smoke and a median in the loss colour, over the medians of the phases as stacked areas (connect, TLS, first byte, body). The stack's top is a sum of medians, so it can differ a little from the median of the totals. The tooltip adds the phases, and for a single run the status and TLS version of its last answer.
- **Hover:** the tooltip shows time, median, loss, path, and the hop table (host, AS, loss, avg, best, worst). Hops are shown by reverse DNS name and AS number, not by IP address; the address appears only where a hop has no name (and on the target page's hop details). Hops that differ from the previous step are highlighted. Loss at an intermediate hop but not at later hops is shown greyed and italic as probable ICMP rate limiting, the classic mtr misreading.
- **Pin:** click pins the tooltip; arrow keys step through time; Esc releases. On a target page the URL follows the pinned point (`/target/ISP/decix?pin=30h,<unix ts>`), so a link shows exactly that trace; a pinned tooltip on any page links to its point on the target page. A linked point that has left its range (a 3-h link a day later) is pinned in the shortest longer range that still holds it, on its bucket.
- **Colour scheme:** light or dark by the system setting; a header button switches to the other one. Only a choice that differs from the system setting is kept (`localStorage`), so switching back follows the system again. A small script in `<head>` (`theme.js`, not deferred) applies it before the first paint; without JavaScript the button stays hidden. A chosen light scheme declares `color-scheme: only light`, so that Chrome's automatic dark mode for web contents (a flag on desktop, a setting on Android) does not darken it again on the next page.
- Narrow screens: navigation on top, tooltip below the graph in the page flow (it pushes the next graph down instead of covering it), AS column hidden, legend values kept with their labels.

Pages: `/` (the status page), `/target/<tree path>` for groups and targets, each name path-escaped. A pinned point is the query `?pin=<range>,<unix time>`, set by the script with `history.replaceState`; the server ignores it. In demo mode every page is labelled "demo data".

Rendering: HTML pages are rendered on the server (Go `html/template`), navigation works without JavaScript. One small script draws graphs from compact JSON (`/api/series?target=..&range=..`) and fetches traces on hover (`/api/trace?target=..&ts=..`), cached in the page. Static files (`/static/`) carry an ETag from their content and `Cache-Control: no-cache`: browsers revalidate on every page load and get a 304 while a file is unchanged, so a changed stylesheet or script is never stale. Planned later: drag to zoom, custom ranges.

### API

Read-only JSON, `GET` only; errors are `{"error": "..."}` with a 4xx/5xx status, and a server without config and database answers 503. The cost of a request is bounded by the config: ranges come from a fixed list, and no parameter is a count or a host.

- `/api/tree`: the target tree. Every node has `key` (tree path, `""` for the root), `menu`, `title` and optionally `remark`, `hide`, `children`. Measured targets add `host`, `probe` (type), `pings`, `step`, `trace` (bool), `unsupported`; multi-host graphs add `hosts`. `Cache-Control: max-age=60`.
- `/api/series?target=<key>&range=3h|30h`: raw ping runs of a measured target, `{target, range, step, start, points}`. `points` is a grid of `step` seconds from `start` whose last point is the current step: `null` where no run is stored, else `[loss, s0, s1-s0, s2-s1, ...]`, the lost pings and the sorted RTTs in µs, delta-encoded because small numbers compress better (a full loss is `[loss]`; the median is the sample at index `len/2`). `Cache-Control: max-age=30`. `range=10d|360d`: the same from the 1-h or 1-d rollups ("Rollups and retention"), `step` being 3600 or 86400 and each point a bucket as `[round(sent / runs) − k, q0, q1-q0, ...]`, the last one the open bucket. Only the quantiles sent for these long ranges are rounded to the nearest 10 µs before delta encoding, to fit the size budget; stored data and the median keep µs precision. Buckets after the latest stored rollup (the open one, and a complete one the job has not reached yet) are computed from raw data. Long ranges add `medians`, the exact pooled median in µs per point (`null` for a gap or full loss), and `lost`, per point `[lost, sent]` for the exact loss (the point's own loss is rounded per run, for the colour), and for a traced target `aspaths` (most traces first) and `mix`, per point `[traces, i0, c0, i1, c1, ...]`: the bucket's traces, then its AS paths by index with their counts, most first; traces of paths without an AS path of their own count only in the total. `Cache-Control: max-age=60` (10d), `max-age=300` (360d). Largest with demo data: 12.1 KB gzipped for 10d, 18.0 KB for 360d (`EdgeCases/slow`, a year of demo history), within the budget (checked by a test).
  HTTP targets add `phases`, per point the medians in µs of connect, TLS, first byte and body (`null` without a successful request), and for `3h|30h` `answers`, per point `[status, TLS version]` of the run's last answer (0 for none, the version as in the handshake: 772 is TLS 1.3).
- `/api/multi?target=<key>&range=3h|30h|10d|360d&metric=total|connect|tls|firstbyte|body`: the lines of a multi-host graph, `{target, range, metric, series}`. `series` has one entry per referenced target, in order and each once (references that are not measured targets are left out): `{key, menu, color, dash, step, start, medians, loss}`. `color` numbers the distinct hosts, `dash` the targets of one host. `medians` (µs, `null` without a run or a reply) and `loss` (percent, `null` without a run) are a grid of `step` seconds from `start` as in `/api/series`, each target on its own step. With a `metric` other than `total` (the default) the medians are those of the phase and only HTTP targets are listed, with unchanged `color` and `dash`. `phases` are the averages over the range of an HTTP target's phase medians. Cost: one range query per referenced target, bounded by the config. `Cache-Control` as for `/api/series`.
- `/api/trace?target=<key>&ts=<unix time>`: the stored trace of a measured target at one step (`ts` a multiple of the target's `step`), `{target, ts, reached, path, hops, prev}`, for the hover tooltip. `path` is the path id. `hops` lists the hops in TTL order, each `{addrs, sent, recv, best, avg, worst}` with RTTs in µs (0 without replies); `addrs` is a list of `{addr, name, asn}` (one entry from mtr, more only in traces of the removed built-in tracer, none for a hop that never answered), `name` `""` and `asn` 0 where mtr had none, both from `addrs` (the latest known, not as of that step). `prev` is the target's previous stored trace, however far back, as `{ts, path, hops}` with only the addresses per hop (`[["192.0.2.1"], [], ...]`), so the tooltip can highlight hops that changed without a second request; `null` if there is none. No trace at that step: 404. Cost: two indexed lookups and one address query, independent of the request. With `range=10d|360d` and `ts` the start of a bucket, the bucket's dominant path with its aggregated hop statistics instead, `traces` being the number of traces of that path in the bucket; `reached` says whether its last hop answered, `prev` is `null`. `Cache-Control: max-age=300` (names may still change). A 30-hop trace is about 1 KB gzipped; a test keeps it under 4 KB.
- `/api/routes?target=<key>`: route history of a traced target for the ribbon and the change markers, over the 10-day range (traces from 24 h earlier are read for the lookback): `{target, step, start, aspaths, steps, changes}`. `aspaths` lists the AS paths by letter order (`[[64500, 1299, 16509], ...]`); `steps` is a grid of `step` seconds from `start` to the current step like `/api/series`' points, each the index into `aspaths` or `null` (no trace yet); `changes` lists `{ts, kind: "as"|"ip", from, to, hops: [{ttl, addr, name, asn}]}` oldest first, `from`/`to` being `aspaths` indexes. Cost: one range query over traces and their distinct paths, bounded by the range. `Cache-Control: max-age=60`. A test keeps an ECMP-heavy target under 4 KB gzipped.

Sizes with demo data, gzipped by a reverse proxy: tree 2.3 KB; a 30-h series 9.6 KB for a nearby target, 14.8 KB for a distant one, 18.2 KB for the wide-spread edge case `EdgeCases/slow`, within the 20-KB budget (checked by a test). Plain RTTs instead of deltas would be 29–42 % larger gzipped (20.7 KB for the distant target, over budget). If real data comes closer, rounding to 10 µs is the next lever.

### Performance budget

- App shell (HTML + CSS + JS) of any page: ≤ 30 KB gzipped. No external requests: no CDNs, web fonts or analytics.
- Series JSON for one graph: ≤ 20 KB gzipped (360 points × 20 samples as integers).
- Target page with four graphs: first render < 200 ms on the LAN.
- The mock is 30 KB, 12 KB gzipped, including its fake data generator.

## Container

- Image: Alpine with `mtr` and the static binary, about 24 MB; releases on `ghcr.io/lucron/smokemtr`.
- Runs as UID 1000 (under Docker as root, which alone gets added capabilities there; `examples/compose`), `cap_drop: ALL`, `no-new-privileges`, read-only root filesystem, sysctl `net.ipv4.ping_group_range: "0 2147483647"`.
- Mounts: `/config` (read-only, SmokePing format), `/data` (SQLite).
- Health: `smokemtr healthcheck` subcommand queries `/healthz` (no curl in the image).
- One port, HTTP. TLS and access control belong to the reverse proxy.
- Network: a bridge network with IPv6 is enough. With its own LAN address (macvlan and SLAAC) probes leave without address translation on the host, and the UI is reached by the reverse proxy over a second, bridge network.

## Dependencies

| Need | Choice |
| --- | --- |
| ICMP/IP socket options | `golang.org/x/net` (`icmp`, `ipv4`, `ipv6`), `golang.org/x/sys` |
| Storage | `modernc.org/sqlite`; linked indirectly: `modernc.org/libc`, `mathutil`, `memory`, `github.com/dustin/go-humanize`, `github.com/google/uuid`, `github.com/remyoudompheng/bigfft`; on macOS, `github.com/mattn/go-isatty` and `github.com/ncruces/go-strftime` for libc's terminal and time formatting support (already in `go.mod`) |
| DNS probe (later) | `github.com/miekg/dns` |
| Everything else | standard library |
| Front end | vanilla JS + canvas; no framework, no npm, no build step |

The allowlist `docs/dependencies.txt` is enforced by `./dev.sh check`; it must also list indirect modules.

## Later

Not implemented yet, in no fixed order; details of some in [ideas.md](ideas.md).

- `DNS` and `TCPPing` probes, a hop heatmap (rows = TTL, x = time, colour = latency/loss). Proof of concept with generated data: `mock/heatmap.html` (latency above each hop's usual value, RTT or loss; loss that a later hop does not have hatched as rate limiting; rows that changed router marked).
- Alerts: SmokePing patterns plus "path changed", mail via SMTP. Remote probes posting results over HTTP (SmokePing `Slaves` equivalent).
