# Ideas

Possible extensions. Nothing here is decided or scheduled.

## Latency by DNS resolver

CDNs choose the server they hand out by the resolver that asks, not by the client. The same host name can therefore have very different latency depending on which resolver a client uses. SmokeMTR could show this: resolve each target through several resolvers, ping every resulting address, and graph the latencies side by side.

**Observed** in a single step of two instances side by side: SmokePing resolved through Google DNS (`8.8.8.8`), SmokeMTR through the local resolver. Both measured the same 69 targets. 61 agreed within about ±6 % (median difference +0.6 %); 8 differed by 13–58 %:

| Target | Host | SmokePing (8.8.8.8) | SmokeMTR (local) |
| --- | --- | --- | --- |
| Content/Apple | www.apple.com | 23.0 ms | 9.6 ms |
| Content/Microsoft | www.microsoft.com | 23.0 ms | 9.6 ms |
| CDN/AzureCDN | ajax.aspnetcdn.com | 21.1 ms | 9.4 ms |
| CDN/Akamai | www.akamai.com | 18.5 ms | 10.0 ms |
| Content/Steam | store.steampowered.com | 18.1 ms | 9.6 ms |
| Content/ARD | www.ardmediathek.de | 18.0 ms | 10.1 ms |
| Infrastructure/RIPE | www.ripe.net | 18.5 ms | 12.7 ms |
| AWS/sa-east-1 | s3-sa-east-1.amazonaws.com | 215.2 ms | 186.2 ms |

The Akamai-hosted names make up most of the gap: through Google DNS they resolve to Akamai servers about 20 ms away, through the local resolver to servers about 10 ms away. The two AWS and RIPE values look more like rotation among the addresses of a name; a single step cannot tell these causes apart.

**Decision for now:** SmokeMTR keeps the local resolver. It is what the devices in the same network use, so the graphs show the latency they actually get.

**Possible shape:**

- A resolver list in the config (local, ISP, `8.8.8.8`, `1.1.1.1`, `9.9.9.9`, …), with a per-target opt-in for host names that resolve differently.
- Per step and resolver: the answer (addresses, TTL, how long the lookup took) and a ping run to the first address. Store the address with each run, so a change of CDN server is visible.
- A graph with one median line per resolver, and a table: resolver, address, AS, median.
- Points to check: does the resolver pass on ECS (EDNS Client Subnet), and does the answer differ over IPv4 and IPv6? Answers rotate between lookups, so record several samples per step, not one.
- Cost: one lookup and one ping run per resolver and target. Only for opted-in targets, and never triggered by a visitor (AGENTS.md, "Public exposure").

## HTTPS load times

Ping shows how far away a server is, not how fast a site answers. An HTTPS probe would measure what a browser waits for: per run the time for the DNS lookup, TCP connect, TLS handshake, time to first byte and the total. This is the `Curl` probe in [design.md](design.md) ("Later"); SmokePing's `Curl` graphs only the total.

**Why it is interesting here:** for targets behind a CDN or proxy (e.g. `chatgpt.com` and `grok.com` behind Cloudflare, `gemini.google.com` at Google's edge) the ping ends at the nearest edge server, about 8 ms away. The time to first byte includes the way to the origin and the server's own work, so it shows what ping hides.

**Possible shape:**

- Implemented with the standard library: `net/http` plus `net/http/httptrace` for the phase timestamps, `crypto/tls` for the handshake. No curl binary, no new module.
- Config: SmokePing's `Curl` probe and its `urlformat` (e.g. `https://%host%/`), so existing configs keep working; `pings` requests per step, spaced like the pings.
- Each request on a fresh connection (no keep-alive, no TLS session resumption), so every run includes connect and handshake. Connect to the address the ping used, with the host name as SNI and `Host`, so latency, trace and load time refer to the same server.
- Store per run the phase times, the HTTP status, the TLS version and the response size; count a failed request or a status ≥ 500 as loss. Read only the headers and a bounded part of the body (e.g. 64 KB), never whole pages.
- Graph: the total like a latency graph (median and smoke), the phases as stacked medians; the tooltip shows the phases of the hovered step.
- Points to check: HTTP/2 vs HTTP/1.1 (the first byte differs), redirects (follow none and measure the first answer, or follow and add up?), bot protection (Cloudflare challenges with 403/503 would distort the values: send an honest User-Agent and check per target), IPv4 and IPv6 like the pings.
- Cost: a full TLS connection per request; for about 70 targets × 20 requests every 5 minutes that is about 5 requests/s. Fewer requests per step than pings (e.g. 3–5) and an opt-in per target keep the load low and polite. Never triggered by a visitor (AGENTS.md, "Public exposure").
