Traces of six targets, measured over about a day and exported from
`smokemtr.db`; the hops of the local network and the ISP are replaced by
documentation addresses, invented names and AS64500. Per target the traces in
time order (`ts`, `reached`, `hops` as sorted address lists, `[]`
for a silent hop) and the `addrs` entries of their addresses.

`*.changes.json` are the changes a reference implementation of the rules in
docs/design.md, "Path changes", finds over the whole file: `ts`, `kind`, and
for IP-only changes the TTLs of the new hops, for AS path changes the new AS
path. Lookback and warm-up apply within the file.

| File | Shows |
| --- | --- |
| AWS_us-east-1 | ECMP between two AS paths (AS14618, AS16509): no change |
| World_InternetArchive | new routers on almost every trace, all in the destination AS: no change |
| Content_Telekom | ECMP among a few router paths: no change |
| AWS_us-west-1 | Telia reroutes; reached traces with a silent last hop |
| ISP_gateway | stable two-hop route |
| World_Hillsboro | Telia reroutes |
