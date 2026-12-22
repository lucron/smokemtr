package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"
	"unicode/utf8"
)

// Trace is one trace of a target. Hops run from TTL 1; a hop that never
// answered has no addresses.
type Trace struct {
	TS      time.Time // step timestamp, whole seconds; the ping run's
	Reached bool      // the destination answered
	Hops    []TraceHop
	PathID  int64 // set on read; AddTrace ignores it
}

// TraceHop is the outcome at one TTL. Best, Avg and Worst are in µs and 0
// without replies.
type TraceHop struct {
	Addrs            []netip.Addr // everything that answered, in any order; IPv4-mapped IPv6 counts as IPv4
	Sent, Recv       int
	Best, Avg, Worst uint32

	// Name and ASN are what mtr reported for the hop's address: reverse DNS
	// name ("" if none) and origin AS (0 if none). AddTrace keeps them in
	// addrs, per address, and only for a hop with exactly one address (mtr
	// reports one); they are not part of the path or the hop statistics, so
	// they never change a path's identity. Traces returns them empty: see
	// AddrInfos.
	Name string
	ASN  int
}

// MaxNameLen is the longest reverse DNS name stored.
const MaxNameLen = 253

// AddrInfo is what the latest stored trace through an address reported.
type AddrInfo struct {
	Name string    // reverse DNS name, "" if none
	ASN  int       // origin AS, 0 if none
	Seen time.Time // step of that trace
}

// PathSpan is a stretch of steps over which a target's traces had the same
// path: from the first to the latest trace with it, however many steps
// without a trace lie between.
type PathSpan struct {
	PathID      int64
	First, Last time.Time
}

func (t Trace) validate() error {
	if t.TS.Nanosecond() != 0 {
		return fmt.Errorf("trace at %v: timestamp not in whole seconds", t.TS)
	}
	for i, h := range t.Hops {
		if h.Sent < 0 || h.Recv < 0 || h.Recv > h.Sent {
			return fmt.Errorf("trace at %v: hop %d: %d replies to %d probes", t.TS, i+1, h.Recv, h.Sent)
		}
		if len(h.Name) > MaxNameLen || !utf8.ValidString(h.Name) {
			return fmt.Errorf("trace at %v: hop %d: invalid name", t.TS, i+1)
		}
		if h.ASN < 0 || int64(h.ASN) > math.MaxUint32 {
			return fmt.Errorf("trace at %v: hop %d: AS number %d out of range", t.TS, i+1, h.ASN)
		}
	}
	return nil
}

// AddTrace stores a trace of a target in one transaction: the path (once for
// all traces with the same hops), the trace, the target's route history, and
// the names and AS numbers of its hop addresses (addrs; an entry is only
// updated from a newer step, and an empty name or AS 0 keeps the known one,
// so that a lookup mtr could not finish once does not erase it).
// A trace for a step that already has one is an error, and nothing is stored.
func (s *Store) AddTrace(ctx context.Context, targetID int64, t Trace) error {
	return s.AddTraces(ctx, targetID, []Trace{t})
}

// AddTraces stores traces of a target in one transaction, in the order
// given, with the semantics of AddTrace. A step that already has a trace, or
// repeats within the batch, is an error, and nothing is stored.
func (s *Store) AddTraces(ctx context.Context, targetID int64, ts []Trace) error {
	type prepared struct {
		hops, hash []byte
	}
	prep := make([]prepared, len(ts))
	for i, t := range ts {
		if err := t.validate(); err != nil {
			return err
		}
		hops, err := encodePath(t.Hops)
		if err != nil {
			return fmt.Errorf("trace at %v: %w", t.TS, err)
		}
		prep[i] = prepared{hops, pathHash(hops)}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	st, closeStmts, err := prepareTraceStmts(ctx, tx)
	if err != nil {
		return err
	}
	defer closeStmts()
	for i, t := range ts {
		if err := st.add(ctx, targetID, t, prep[i].hops, prep[i].hash); err != nil {
			return err
		}
	}
	if err := st.flush(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

// traceStmts are the statements of AddTraces, prepared once per transaction:
// preparing them per trace costs more than running them.
//
// It also keeps what a batch would otherwise ask the database for again for
// every trace: path ids by hash, the target's latest span, and the address
// entries not written yet. These are plain memoisation of the same updates.
type traceStmts struct {
	pathID, insPath, insTrace, lastSpan, extendSpan, insSpan, upsertAddr *sql.Stmt

	paths map[string]int64
	span  struct {
		loaded, ok        bool
		path, first, last int64
	}
	pending map[string]addrEntry
}

// addrEntry is an address update waiting for the end of the batch, or for a
// different name or AS of the same address.
type addrEntry struct {
	name string
	asn  int
	seen int64
}

func prepareTraceStmts(ctx context.Context, tx *sql.Tx) (*traceStmts, func(), error) {
	st := traceStmts{paths: map[string]int64{}, pending: map[string]addrEntry{}}
	var open []*sql.Stmt
	closeAll := func() {
		for _, s := range open {
			s.Close()
		}
	}
	for _, p := range []struct {
		dst **sql.Stmt
		sql string
	}{
		{&st.pathID, "SELECT id FROM paths WHERE hash = ?"},
		{&st.insPath, "INSERT INTO paths (hash, hops) VALUES (?, ?) RETURNING id"},
		{&st.insTrace, "INSERT INTO traces (target_id, ts, path_id, reached, hopstats) VALUES (?, ?, ?, ?, ?)"},
		{&st.lastSpan, "SELECT path_id, first_ts, last_ts FROM path_spans WHERE target_id = ? ORDER BY first_ts DESC LIMIT 1"},
		{&st.extendSpan, "UPDATE path_spans SET last_ts = ? WHERE target_id = ? AND first_ts = ?"},
		{&st.insSpan, "INSERT INTO path_spans (target_id, path_id, first_ts, last_ts) VALUES (?, ?, ?, ?)"},
		{&st.upsertAddr, `
INSERT INTO addrs (addr, name, asn, seen) VALUES (?, ?, ?, ?)
ON CONFLICT (addr) DO UPDATE SET
	name = coalesce(nullif(excluded.name, ''), addrs.name),
	asn = coalesce(nullif(excluded.asn, 0), addrs.asn),
	seen = excluded.seen
WHERE excluded.seen > addrs.seen`},
	} {
		stmt, err := tx.PrepareContext(ctx, p.sql)
		if err != nil {
			closeAll()
			return nil, nil, err
		}
		*p.dst = stmt
		open = append(open, stmt)
	}
	return &st, closeAll, nil
}

func (st *traceStmts) add(ctx context.Context, targetID int64, t Trace, hops, hash []byte) error {
	ts := t.TS.Unix()
	pathID, ok := st.paths[string(hash)]
	if !ok {
		err := st.pathID.QueryRowContext(ctx, hash).Scan(&pathID)
		if errors.Is(err, sql.ErrNoRows) {
			err = st.insPath.QueryRowContext(ctx, hash, hops).Scan(&pathID)
		}
		if err != nil {
			return fmt.Errorf("trace at %v: path: %w", t.TS, err)
		}
		st.paths[string(hash)] = pathID
	}
	_, err := st.insTrace.ExecContext(ctx, targetID, ts, pathID, t.Reached, encodeHopStats(t.Hops))
	if err != nil {
		return fmt.Errorf("trace at %v: %w", t.TS, err)
	}

	// Extend the target's latest span if the path is the same, else start one.
	sp := &st.span
	if !sp.loaded {
		err = st.lastSpan.QueryRowContext(ctx, targetID).Scan(&sp.path, &sp.first, &sp.last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("trace at %v: path span: %w", t.TS, err)
		}
		sp.loaded, sp.ok = true, err == nil
	}
	if sp.ok && sp.path == pathID && ts > sp.last {
		_, err = st.extendSpan.ExecContext(ctx, ts, targetID, sp.first)
		sp.last = ts
	} else {
		_, err = st.insSpan.ExecContext(ctx, targetID, pathID, ts, ts)
		if !sp.ok || ts > sp.first { // else the latest span stays the latest
			sp.ok, sp.path, sp.first, sp.last = true, pathID, ts, ts
		}
	}
	if err != nil {
		return fmt.Errorf("trace at %v: path span: %w", t.TS, err)
	}

	for _, h := range t.Hops {
		if len(h.Addrs) != 1 {
			continue
		}
		key := string(h.Addrs[0].Unmap().AsSlice())
		e, pending := st.pending[key]
		if pending && e.name == h.Name && e.asn == h.ASN {
			// The same update again: only the newest step counts.
			e.seen = max(e.seen, ts)
			st.pending[key] = e
			continue
		}
		if pending {
			if err := st.writeAddr(ctx, key, e); err != nil {
				return fmt.Errorf("trace at %v: address %v: %w", t.TS, h.Addrs[0], err)
			}
		}
		st.pending[key] = addrEntry{h.Name, h.ASN, ts}
	}
	return nil
}

// writeAddr applies an address update; see AddTrace for the rules.
func (st *traceStmts) writeAddr(ctx context.Context, key string, e addrEntry) error {
	_, err := st.upsertAddr.ExecContext(ctx, []byte(key), e.name, e.asn, e.seen)
	return err
}

// flush writes the pending address updates.
func (st *traceStmts) flush(ctx context.Context) error {
	for key, e := range st.pending {
		if err := st.writeAddr(ctx, key, e); err != nil {
			return fmt.Errorf("address: %w", err)
		}
	}
	clear(st.pending)
	return nil
}

// AddrInfos returns what is known of the given addresses; addresses never
// reported are missing from the map. IPv4-mapped IPv6 counts as IPv4.
func (s *Store) AddrInfos(ctx context.Context, addrs []netip.Addr) (map[netip.Addr]AddrInfo, error) {
	infos := make(map[netip.Addr]AddrInfo, len(addrs))
	const chunk = 500
	for len(addrs) > 0 {
		n := min(len(addrs), chunk)
		args := make([]any, n)
		for i, a := range addrs[:n] {
			if !a.IsValid() {
				return nil, errors.New("invalid address")
			}
			args[i] = a.Unmap().AsSlice()
		}
		addrs = addrs[n:]
		rows, err := s.db.QueryContext(ctx,
			"SELECT addr, name, asn, seen FROM addrs WHERE addr IN (?"+strings.Repeat(",?", n-1)+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw []byte
			var i AddrInfo
			var seen int64
			if err = rows.Scan(&raw, &i.Name, &i.ASN, &seen); err != nil {
				break
			}
			a, ok := netip.AddrFromSlice(raw)
			if !ok {
				err = fmt.Errorf("stored address of %d bytes", len(raw))
				break
			}
			i.Seen = time.Unix(seen, 0)
			infos[a] = i
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return infos, nil
}

// LastTrace returns the timestamp of the latest stored trace of a target, and
// false if there is none.
func (s *Store) LastTrace(ctx context.Context, targetID int64) (time.Time, bool, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT max(ts) FROM traces WHERE target_id = ?", targetID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(ts.Int64, 0), true, nil
}

// traceSelect is the query shared by the trace readers; they add WHERE and
// ORDER BY.
const traceSelect = `
SELECT t.ts, t.path_id, t.reached, t.hopstats, p.hops
FROM traces t JOIN paths p ON p.id = t.path_id
`

type rowScanner interface{ Scan(dest ...any) error }

// scanTrace decodes one row of traceSelect.
func scanTrace(r rowScanner) (Trace, error) {
	var unix int64
	var stats, path []byte
	var t Trace
	if err := r.Scan(&unix, &t.PathID, &t.Reached, &stats, &path); err != nil {
		return Trace{}, err
	}
	var err error
	if t.Hops, err = decodePath(path); err == nil {
		err = decodeHopStats(stats, t.Hops)
	}
	if err != nil {
		return Trace{}, fmt.Errorf("trace at %d: %w", unix, err)
	}
	t.TS = time.Unix(unix, 0)
	return t, nil
}

// Traces returns the traces of a target with from <= TS < to, ordered by
// time. The addresses of a hop come sorted bytewise (the
// canonical order of the path encoding), not as they were given.
func (s *Store) Traces(ctx context.Context, targetID int64, from, to time.Time) ([]Trace, error) {
	return queryTraces(ctx, s.db, targetID, from, to)
}

// TracePath is the identity of one trace, without hop timings or addresses.
// Paths loads the addresses once per distinct path.
type TracePath struct {
	TS      time.Time
	PathID  int64
	Reached bool
}

// TracePaths returns the route identities with from <= TS < to, ordered by
// time. Route analysis needs these columns, not the hop statistics.
func (s *Store) TracePaths(ctx context.Context, targetID int64, from, to time.Time) ([]TracePath, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT ts, path_id, reached FROM traces
WHERE target_id = ? AND ts >= ? AND ts < ? ORDER BY ts`, targetID, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var traces []TracePath
	for rows.Next() {
		var unix int64
		var t TracePath
		if err := rows.Scan(&unix, &t.PathID, &t.Reached); err != nil {
			return nil, err
		}
		t.TS = time.Unix(unix, 0)
		traces = append(traces, t)
	}
	return traces, rows.Err()
}

func queryTraces(ctx context.Context, q querier, targetID int64, from, to time.Time) ([]Trace, error) {
	rows, err := q.QueryContext(ctx, traceSelect+
		"WHERE t.target_id = ? AND t.ts >= ? AND t.ts < ? ORDER BY t.ts", targetID, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []Trace
	for rows.Next() {
		t, err := scanTrace(rows)
		if err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	return ts, rows.Err()
}

// TraceAt returns the trace of a target at exactly ts, and false if there is
// none.
func (s *Store) TraceAt(ctx context.Context, targetID int64, ts time.Time) (Trace, bool, error) {
	return s.oneTrace(ctx, "WHERE t.target_id = ? AND t.ts = ?", targetID, ts.Unix())
}

// TraceBefore returns the latest trace of a target with TS < ts, and false if
// there is none.
func (s *Store) TraceBefore(ctx context.Context, targetID int64, ts time.Time) (Trace, bool, error) {
	return s.oneTrace(ctx, "WHERE t.target_id = ? AND t.ts < ? ORDER BY t.ts DESC LIMIT 1", targetID, ts.Unix())
}

func (s *Store) oneTrace(ctx context.Context, where string, args ...any) (Trace, bool, error) {
	t, err := scanTrace(s.db.QueryRowContext(ctx, traceSelect+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Trace{}, false, nil
	}
	return t, err == nil, err
}

// PathSpans returns the spans of a target that overlap from <= t < to,
// ordered by time.
func (s *Store) PathSpans(ctx context.Context, targetID int64, from, to time.Time) ([]PathSpan, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT path_id, first_ts, last_ts FROM path_spans
WHERE target_id = ? AND first_ts < ? AND last_ts >= ?
ORDER BY first_ts`, targetID, to.Unix(), from.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ps []PathSpan
	for rows.Next() {
		var p PathSpan
		var first, last int64
		if err := rows.Scan(&p.PathID, &first, &last); err != nil {
			return nil, err
		}
		p.First, p.Last = time.Unix(first, 0), time.Unix(last, 0)
		ps = append(ps, p)
	}
	return ps, rows.Err()
}

// PathID returns the id of the path with the hops' addresses, adding it if
// it is new, without storing a trace. Only Addrs are looked at.
func (s *Store) PathID(ctx context.Context, hops []TraceHop) (int64, error) {
	enc, err := encodePath(hops)
	if err != nil {
		return 0, err
	}
	var id int64
	err = s.db.QueryRowContext(ctx, `
INSERT INTO paths (hash, hops) VALUES (?, ?)
ON CONFLICT (hash) DO UPDATE SET hash = excluded.hash
RETURNING id`, pathHash(enc), enc).Scan(&id)
	return id, err
}

// Paths returns the hop addresses of the paths with the given ids, per TTL;
// ids that do not exist are missing from the map.
func (s *Store) Paths(ctx context.Context, ids []int64) (map[int64][][]netip.Addr, error) {
	paths := make(map[int64][][]netip.Addr, len(ids))
	const chunk = 500
	for len(ids) > 0 {
		n := min(len(ids), chunk)
		args := make([]any, n)
		for i, id := range ids[:n] {
			args[i] = id
		}
		ids = ids[n:]
		rows, err := s.db.QueryContext(ctx,
			"SELECT id, hops FROM paths WHERE id IN (?"+strings.Repeat(",?", n-1)+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var raw []byte
			var hops []TraceHop
			if err = rows.Scan(&id, &raw); err != nil {
				break
			}
			if hops, err = decodePath(raw); err != nil {
				err = fmt.Errorf("path %d: %w", id, err)
				break
			}
			p := make([][]netip.Addr, len(hops))
			for i, h := range hops {
				p[i] = h.Addrs
			}
			paths[id] = p
		}
		if err == nil {
			err = rows.Err()
		}
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return paths, nil
}
