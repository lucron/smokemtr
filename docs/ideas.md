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
