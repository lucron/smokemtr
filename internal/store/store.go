// Package store keeps targets and measurements in SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// migrations[i] brings a database from schema version i to i+1. The version
// is kept in SQLite's user_version. The live database holds data since v1, so
// entries are never edited, only added: a migration must keep the data.
var migrations = []string{
	// v1: database mode, targets and ping runs.
	`
CREATE TABLE meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE targets (
	id   INTEGER PRIMARY KEY,
	key  TEXT NOT NULL UNIQUE, -- tree path, e.g. ISP/decix
	host TEXT NOT NULL
) STRICT;

CREATE TABLE pings (
	target_id INTEGER NOT NULL REFERENCES targets (id),
	ts        INTEGER NOT NULL, -- step timestamp, unix seconds
	loss      INTEGER NOT NULL, -- pings without an answer
	median_us INTEGER,          -- NULL if all pings were lost
	samples   BLOB NOT NULL,    -- received RTTs, sorted, little-endian uint32 µs
	PRIMARY KEY (target_id, ts)
) STRICT, WITHOUT ROWID;
`,
	// v2: traces. A path is a hop sequence, stored once; see pathcodec.go.
	`
CREATE TABLE paths (
	id   INTEGER PRIMARY KEY,
	hash BLOB NOT NULL UNIQUE, -- first 16 bytes of SHA-256 over hops
	hops BLOB NOT NULL         -- canonical encoding of the addresses and flags per TTL
) STRICT;

CREATE TABLE traces (
	target_id INTEGER NOT NULL REFERENCES targets (id),
	ts        INTEGER NOT NULL, -- step timestamp, unix seconds
	path_id   INTEGER NOT NULL REFERENCES paths (id),
	reached   INTEGER NOT NULL CHECK (reached IN (0, 1)), -- the destination answered
	hopstats  BLOB NOT NULL,    -- per hop: sent, received, best, avg, worst (varints, µs)
	PRIMARY KEY (target_id, ts)
) STRICT, WITHOUT ROWID;

CREATE TABLE path_spans (
	target_id INTEGER NOT NULL REFERENCES targets (id),
	path_id   INTEGER NOT NULL REFERENCES paths (id),
	first_ts  INTEGER NOT NULL, -- step of the first trace of the span
	last_ts   INTEGER NOT NULL, -- step of the latest trace of the span
	PRIMARY KEY (target_id, first_ts)
) STRICT, WITHOUT ROWID;
`,
	// v3: what mtr reported for a hop address: reverse DNS name and origin AS.
	`
CREATE TABLE addrs (
	addr BLOB PRIMARY KEY, -- 4 bytes (IPv4) or 16 bytes (IPv6)
	name TEXT NOT NULL,    -- '' if none
	asn  INTEGER NOT NULL, -- 0 if none
	seen INTEGER NOT NULL  -- step of the trace that reported it, unix seconds
) STRICT, WITHOUT ROWID;
`,
	// v4: rollups of ping runs and traces per hour and per day; see rollup.go.
	`
CREATE TABLE rollups (
	target_id INTEGER NOT NULL REFERENCES targets (id),
	res       INTEGER NOT NULL CHECK (res IN (3600, 86400)), -- bucket length in seconds
	ts        INTEGER NOT NULL, -- start of the bucket, UTC, unix seconds
	runs      INTEGER NOT NULL, -- ping runs in the bucket, at least 1
	sent      INTEGER NOT NULL, -- pings sent in them
	loss      INTEGER NOT NULL, -- pings without an answer
	median_us INTEGER,          -- median of the pooled RTTs; NULL if all pings were lost
	quantiles BLOB NOT NULL,    -- quantiles of the pooled RTTs, little-endian uint32 µs
	path_mix  BLOB NOT NULL,    -- varints: entries, then path id and trace count each; empty without traces
	path_id   INTEGER REFERENCES paths (id), -- dominant path; NULL without traces
	hopstats  BLOB,             -- hop statistics of the dominant path's traces; NULL without traces
	PRIMARY KEY (target_id, res, ts)
) STRICT, WITHOUT ROWID;
`,
	// v5: HTTP runs. pings.http is NULL for ping runs, rollups.phases NULL for
	// buckets without a successful HTTP request.
	`
ALTER TABLE pings ADD COLUMN http BLOB;    -- status, TLS version, phase times; see http.go
ALTER TABLE rollups ADD COLUMN phases BLOB; -- medians of the phases, little-endian uint32 µs
`,
}

// Version is the schema version this binary writes.
var Version = len(migrations)

// Mode says whether a database holds measurements or generated demo data. It
// is set when the database is created and never changes, so that demo mode
// cannot write into a database with real measurements, nor a live server
// show demo data as real.
type Mode string

const (
	Live Mode = "live"
	Demo Mode = "demo"
)

// Store is an open database. It is safe for concurrent use.
type Store struct {
	db   *sql.DB
	mode Mode
}

// Open opens or creates the database file at path and brings its schema up
// to date. A new database gets the given mode; an existing one must have it.
// Open also refuses a database written by a newer binary and a file that
// holds other tables but no schema version.
func Open(ctx context.Context, path string, mode Mode) (*Store, error) {
	if mode != Live && mode != Demo {
		return nil, fmt.Errorf("invalid database mode %q", mode)
	}
	// Pragmas in the DSN apply to every connection of the pool. Every
	// transaction writes, so it takes the write lock at BEGIN (immediate) and
	// waits for it with busy_timeout instead of failing on a lock upgrade.
	q := url.Values{
		"_pragma": {
			"busy_timeout(5000)",
			"journal_mode(WAL)",
			"synchronous(NORMAL)",
			"foreign_keys(1)",
		},
		"_txlock": {"immediate"},
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, mode: mode}
	if err := s.migrate(ctx, mode); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// Mode returns the database's mode.
func (s *Store) Mode() Mode { return s.mode }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context, mode Mode) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var v, tables int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	switch {
	case v > Version:
		return fmt.Errorf("schema version %d is newer than this binary's %d", v, Version)
	case v == Version:
		return checkMode(ctx, tx, mode)
	case v == 0:
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables)
		if err != nil {
			return err
		}
		if tables > 0 {
			return errors.New("not a SmokeMTR database: tables but no schema version")
		}
	}
	for i := v; i < Version; i++ {
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			return fmt.Errorf("migration to schema version %d: %w", i+1, err)
		}
	}
	if v == 0 {
		if _, err := tx.ExecContext(ctx, "INSERT INTO meta (key, value) VALUES ('mode', ?)", string(mode)); err != nil {
			return err
		}
	}
	if err := checkMode(ctx, tx, mode); err != nil {
		return err
	}
	// PRAGMA takes no parameters; Version is an integer.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", Version)); err != nil {
		return err
	}
	return tx.Commit()
}

func checkMode(ctx context.Context, tx *sql.Tx, want Mode) error {
	var got string
	err := tx.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'mode'").Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("database has no mode")
	}
	if err != nil {
		return err
	}
	if Mode(got) != want {
		return fmt.Errorf("database holds %s data, refusing to open it in %s mode", got, want)
	}
	return nil
}

// Target is a measured target. Key is its path in the target tree; rows stay
// when a target leaves the config, so its history is kept.
type Target struct {
	ID   int64
	Key  string
	Host string
}

// PutTarget adds the target with the given key, or updates its host, and
// returns its id.
func (s *Store) PutTarget(ctx context.Context, key, host string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
INSERT INTO targets (key, host) VALUES (?, ?)
ON CONFLICT (key) DO UPDATE SET host = excluded.host
RETURNING id`, key, host).Scan(&id)
	return id, err
}

// TargetID returns the id of the target with the given key, and false if
// there is none.
func (s *Store) TargetID(ctx context.Context, key string) (int64, bool, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, "SELECT id FROM targets WHERE key = ?", key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// Targets returns all targets, ordered by key.
func (s *Store) Targets(ctx context.Context) ([]Target, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, key, host FROM targets ORDER BY key")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ts []Target
	for rows.Next() {
		var t Target
		if err := rows.Scan(&t.ID, &t.Key, &t.Host); err != nil {
			return nil, err
		}
		ts = append(ts, t)
	}
	return ts, rows.Err()
}

// Ping is one ping run of a target: Loss pings went unanswered, Samples are
// the round-trip times of the others in µs, sorted ascending. The run's size
// is Loss + len(Samples). In a run of HTTP requests the pings are requests and
// the samples their total times, and HTTP holds the rest.
type Ping struct {
	TS      time.Time // step timestamp, whole seconds
	Loss    int
	Samples []uint32
	HTTP    *HTTPRun // nil for pings
}

// Median returns the median RTT in µs as SmokePing computes it, the sample at
// index len/2 (the upper one for an even count), and false if there are no
// samples.
func (p Ping) Median() (uint32, bool) {
	if len(p.Samples) == 0 {
		return 0, false
	}
	return p.Samples[len(p.Samples)/2], true
}

// AddPings stores ping runs of a target in one transaction. A run for a step
// that is already stored is an error, and nothing is stored.
func (s *Store) AddPings(ctx context.Context, targetID int64, ps []Ping) error {
	for _, p := range ps {
		switch {
		case p.Loss < 0:
			return fmt.Errorf("ping at %v: negative loss %d", p.TS, p.Loss)
		case !slices.IsSorted(p.Samples):
			return fmt.Errorf("ping at %v: samples not sorted", p.TS)
		case p.TS.Nanosecond() != 0:
			return fmt.Errorf("ping at %v: timestamp not in whole seconds", p.TS)
		}
		if p.HTTP != nil {
			if err := p.HTTP.validate(len(p.Samples)); err != nil {
				return fmt.Errorf("ping at %v: %w", p.TS, err)
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx,
		"INSERT INTO pings (target_id, ts, loss, median_us, samples, http) VALUES (?, ?, ?, ?, ?, ?)")
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, p := range ps {
		var median sql.NullInt64
		if m, ok := p.Median(); ok {
			median = sql.NullInt64{Int64: int64(m), Valid: true}
		}
		var run []byte // NULL for pings
		if p.HTTP != nil {
			run = encodeHTTP(*p.HTTP)
		}
		_, err := stmt.ExecContext(ctx, targetID, p.TS.Unix(), p.Loss, median, encodeSamples(p.Samples), run)
		if err != nil {
			return fmt.Errorf("ping at %v: %w", p.TS, err)
		}
	}
	return tx.Commit()
}

// LastPing returns the timestamp of the latest stored ping run of a target,
// and false if there is none.
func (s *Store) LastPing(ctx context.Context, targetID int64) (time.Time, bool, error) {
	var ts sql.NullInt64
	err := s.db.QueryRowContext(ctx, "SELECT max(ts) FROM pings WHERE target_id = ?", targetID).Scan(&ts)
	if err != nil || !ts.Valid {
		return time.Time{}, false, err
	}
	return time.Unix(ts.Int64, 0), true, nil
}

// Pings returns the ping runs of a target with from <= TS < to, ordered by
// time.
func (s *Store) Pings(ctx context.Context, targetID int64, from, to time.Time) ([]Ping, error) {
	return queryPings(ctx, s.db, targetID, from, to)
}

// querier is what the database and a transaction have in common.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryPings(ctx context.Context, q querier, targetID int64, from, to time.Time) ([]Ping, error) {
	rows, err := q.QueryContext(ctx, `
SELECT ts, loss, samples, http FROM pings
WHERE target_id = ? AND ts >= ? AND ts < ?
ORDER BY ts`, targetID, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ps []Ping
	for rows.Next() {
		var ts int64
		var blob, run []byte
		var p Ping
		if err := rows.Scan(&ts, &p.Loss, &blob, &run); err != nil {
			return nil, err
		}
		if p.Samples, err = decodeSamples(blob); err != nil {
			return nil, fmt.Errorf("ping at %d: %w", ts, err)
		}
		if run != nil {
			if p.HTTP, err = decodeHTTP(run, len(p.Samples)); err != nil {
				return nil, fmt.Errorf("ping at %d: %w", ts, err)
			}
		}
		p.TS = time.Unix(ts, 0)
		ps = append(ps, p)
	}
	return ps, rows.Err()
}

// RunSummary is a ping run without its samples: what a sparkline needs.
type RunSummary struct {
	TS       time.Time
	Loss     int
	MedianUS uint32 // 0 if all pings were lost
}

// RunSummaries returns the ping runs of a target with from <= TS < to,
// ordered by time, without decoding their samples.
func (s *Store) RunSummaries(ctx context.Context, targetID int64, from, to time.Time) ([]RunSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT ts, loss, coalesce(median_us, 0) FROM pings
WHERE target_id = ? AND ts >= ? AND ts < ?
ORDER BY ts`, targetID, from.Unix(), to.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rs []RunSummary
	for rows.Next() {
		var ts int64
		var r RunSummary
		if err := rows.Scan(&ts, &r.Loss, &r.MedianUS); err != nil {
			return nil, err
		}
		r.TS = time.Unix(ts, 0)
		rs = append(rs, r)
	}
	return rs, rows.Err()
}

func encodeSamples(s []uint32) []byte {
	b := make([]byte, 0, 4*len(s))
	for _, v := range s {
		b = binary.LittleEndian.AppendUint32(b, v)
	}
	return b
}

func decodeSamples(b []byte) ([]uint32, error) {
	if len(b)%4 != 0 {
		return nil, fmt.Errorf("samples blob of %d bytes, want a multiple of 4", len(b))
	}
	s := make([]uint32, len(b)/4)
	for i := range s {
		s[i] = binary.LittleEndian.Uint32(b[4*i:])
	}
	return s, nil
}
