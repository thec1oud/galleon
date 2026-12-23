package coordpg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thec1oud/galleon/coord"
	"github.com/thec1oud/galleon/errs"
)

// Every change to the store first locks meta's row, in the same implicit
// transaction as the change, so changes take revisions in the order they
// commit. The statement after the lock reads with a snapshot taken once it
// is held, so its conditions see every change committed before.
const lockRevision = `SELECT kv_revision FROM {meta} FOR UPDATE`

// A key with an expiry in the past is absent, whether or not the sweeper
// has deleted it yet. A write judges that, and starts a key's TTL, by the
// clock once it holds the lock (clock): now() is from before it waited.
const (
	live      = `(expires_at IS NULL OR expires_at > now())`
	clock     = `t AS MATERIALIZED (SELECT clock_timestamp() AS now)`
	liveAtNow = `(expires_at IS NULL OR expires_at > t.now)`
)

// put writes a key when its condition holds: $5 is 0 for none, 1 for
// IfAbsent and 2 for IfRevision($6). It returns no revision when the
// condition fails. A key that expired and wasn't swept yet is deleted first,
// with a revision and an event of its own, as the sweeper would have.
const put = `
WITH ` + clock + `, cur AS (
	SELECT revision FROM {kv}, t WHERE key = $1 AND ` + liveAtNow + `
), ok AS (
	SELECT 1 WHERE CASE $5::int
		WHEN 1 THEN NOT EXISTS (SELECT 1 FROM cur)
		WHEN 2 THEN EXISTS (SELECT 1 FROM cur WHERE revision = $6)
		ELSE true END
), dead AS (
	SELECT 1 FROM {kv}, t WHERE key = $1 AND NOT ` + liveAtNow + `
), rev AS (
	UPDATE {meta} SET kv_revision = kv_revision + 1 + (SELECT count(*) FROM dead)
	WHERE EXISTS (SELECT 1 FROM ok) RETURNING kv_revision AS r
), buried AS (
	INSERT INTO {history} (revision, key, value, deleted) SELECT r - 1, $1, NULL, true FROM rev, dead
), wrote AS (
	INSERT INTO {kv} (key, value, revision, expires_at)
	SELECT $1, $2, r, CASE WHEN $3::bigint > 0 THEN t.now + $3::bigint * interval '1 microsecond' END FROM rev, t
	ON CONFLICT (key) DO UPDATE SET value = excluded.value, revision = excluded.revision, expires_at = excluded.expires_at
	RETURNING revision
), logged AS (
	INSERT INTO {history} (revision, key, value, deleted) SELECT revision, $1, $2, false FROM wrote
), told AS (
	SELECT pg_notify($4, $7) FROM wrote
)
SELECT (SELECT revision FROM wrote), (SELECT count(*) FROM told)`

// del deletes a live key, if its revision is $3 when that isn't 0. It
// reports whether the key was live, and whether it was deleted.
const del = `
WITH ` + clock + `, cur AS (
	SELECT revision FROM {kv}, t WHERE key = $1 AND ` + liveAtNow + `
), ok AS (
	SELECT 1 FROM cur WHERE $3::bigint = 0 OR revision = $3
), rev AS (
	UPDATE {meta} SET kv_revision = kv_revision + 1 WHERE EXISTS (SELECT 1 FROM ok) RETURNING kv_revision AS r
), gone AS (
	DELETE FROM {kv} WHERE key = $1 AND EXISTS (SELECT 1 FROM rev) RETURNING key
), logged AS (
	INSERT INTO {history} (revision, key, value, deleted) SELECT r, $1, NULL, true FROM rev, gone
), told AS (
	SELECT pg_notify($2, $4) FROM gone
)
SELECT EXISTS (SELECT 1 FROM cur), (SELECT count(*) FROM gone), (SELECT count(*) FROM told)`

// expireBatch is how many expired keys are deleted at a time, so that
// writers don't wait long for the revision lock, and a sweep that is cut
// short keeps what it did.
const expireBatch = 1000

// expire deletes up to $2 keys whose expiry has passed, each with a revision
// of its own, and returns how many there were.
const expire = `
WITH gone AS (
	DELETE FROM {kv} WHERE key IN (SELECT key FROM {kv} WHERE expires_at <= now() ORDER BY expires_at LIMIT $2)
	RETURNING key
), numbered AS (
	SELECT key, row_number() OVER (ORDER BY key) AS i FROM gone
), base AS (
	SELECT kv_revision AS r FROM {meta}
), logged AS (
	INSERT INTO {history} (revision, key, value, deleted) SELECT r + i, key, NULL, true FROM numbered, base
), rev AS (
	UPDATE {meta} SET kv_revision = kv_revision + (SELECT count(*) FROM gone) WHERE EXISTS (SELECT 1 FROM gone)
), told AS (
	SELECT pg_notify($1, 'k' || key) FROM numbered
)
SELECT count(*) FROM told`

// checkKey refuses a key PostgreSQL can't store. Unlike a lock's, a
// key-value key is read back, and matched by prefix, so it can't be stored
// by its hash. A key within maxKey also fits a notification.
func checkKey(key string) error {
	if !validText(key) {
		return errs.New(errs.InvalidArgument, CodeInvalidArgument, "a key must be valid UTF-8 without NUL bytes")
	}
	if len(key) > maxKey {
		return errs.New(errs.InvalidArgument, CodeInvalidArgument, fmt.Sprintf("a key is %d bytes, over the %d allowed", len(key), maxKey))
	}
	return nil
}

type kv struct{ b *Backend }

func (k kv) Get(ctx context.Context, key string) (coord.Entry, error) {
	if err := k.b.ready(); err != nil {
		return coord.Entry{}, err
	}
	if err := checkKey(key); err != nil {
		return coord.Entry{}, err
	}
	var e coord.Entry
	var rev int64
	err := k.b.pool.QueryRow(ctx, k.b.q.sql(`SELECT value, revision FROM {kv} WHERE key = $1 AND `+live), key).Scan(&e.Value, &rev)
	if errors.Is(err, pgx.ErrNoRows) {
		return coord.Entry{}, coord.ErrNotFound
	}
	if err != nil {
		return coord.Entry{}, k.b.fail(ctx, err)
	}
	e.Key, e.Revision = key, uint64(rev)
	return e, nil
}

func (k kv) Put(ctx context.Context, key string, value []byte, opts ...coord.PutOption) (uint64, error) {
	if err := k.b.ready(); err != nil {
		return 0, err
	}
	if err := checkKey(key); err != nil {
		return 0, err
	}
	o := coord.ApplyPutOptions(opts)
	if o.TTL < 0 {
		return 0, errs.New(errs.InvalidArgument, CodeInvalidArgument, "a key's ttl must not be negative")
	}
	if o.TTL > 0 && o.TTL < time.Microsecond {
		o.TTL = time.Microsecond
	}
	cond := 0
	switch {
	case o.IfAbsent:
		cond = 1
	case o.IfRevision != 0:
		cond = 2
	}
	if value == nil {
		value = []byte{}
	}
	batch := &pgx.Batch{}
	batch.Queue(k.b.q.sql(lockRevision))
	var rev *int64
	var told int64
	batch.Queue(k.b.q.sql(put), key, value, micros(o.TTL), k.b.events, cond, int64(o.IfRevision), "k"+key).
		QueryRow(func(row pgx.Row) error { return row.Scan(&rev, &told) })
	if err := k.b.write(ctx, batch); err != nil {
		return 0, k.b.fail(ctx, err)
	}
	if rev == nil {
		return 0, coord.ErrRevisionMismatch
	}
	if o.TTL > 0 && o.TTL < sweepEvery {
		k.b.sweepAt(o.TTL)
	}
	return uint64(*rev), nil
}

func (k kv) Delete(ctx context.Context, key string, opts ...coord.PutOption) error {
	if err := k.b.ready(); err != nil {
		return err
	}
	if err := checkKey(key); err != nil {
		return err
	}
	o := coord.ApplyPutOptions(opts)
	batch := &pgx.Batch{}
	batch.Queue(k.b.q.sql(lockRevision))
	var existed bool
	var gone, told int64
	batch.Queue(k.b.q.sql(del), key, k.b.events, int64(o.IfRevision), "k"+key).
		QueryRow(func(row pgx.Row) error { return row.Scan(&existed, &gone, &told) })
	if err := k.b.write(ctx, batch); err != nil {
		return k.b.fail(ctx, err)
	}
	if o.IfRevision != 0 && gone == 0 {
		return coord.ErrRevisionMismatch
	}
	return nil
}

// write sends a write once it has one of the slots for them.
func (b *Backend) write(ctx context.Context, batch *pgx.Batch) error {
	select {
	case b.writes <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-b.running.Done():
		return coord.ErrClosed
	}
	defer func() { <-b.writes }()
	return b.pool.SendBatch(ctx, batch).Close()
}

// sweepAt has the sweeper run once d has passed, for a key this node wrote
// with a TTL of d that the sweeper's next round would be late for.
func (b *Backend) sweepAt(d time.Duration) {
	time.AfterFunc(d, func() {
		select {
		case b.sweep <- struct{}{}:
		default:
		}
	})
}

// expireKeys deletes the expired keys, and returns how long until the next
// one expires, or -1 if none will.
func (b *Backend) expireKeys(ctx context.Context) (time.Duration, error) {
	var due bool
	var next *int64
	err := b.pool.QueryRow(ctx, b.q.sql(`
SELECT EXISTS (SELECT 1 FROM {kv} WHERE expires_at <= now()),
	(SELECT (extract(epoch FROM min(expires_at) - now()) * 1000000)::bigint FROM {kv} WHERE expires_at > now())`)).
		Scan(&due, &next)
	if err != nil {
		return -1, err
	}
	// Only take the revision lock when there is something to delete.
	for due {
		var n int64
		batch := &pgx.Batch{}
		batch.Queue(b.q.sql(lockRevision))
		batch.Queue(b.q.sql(expire), b.events, expireBatch).QueryRow(func(row pgx.Row) error { return row.Scan(&n) })
		if err := b.pool.SendBatch(ctx, batch).Close(); err != nil {
			return -1, err
		}
		due = n == expireBatch
	}
	if next == nil {
		return -1, nil
	}
	return time.Duration(*next) * time.Microsecond, nil
}

// watchBatch is how many changes a watcher reads at a time.
const watchBatch = 100

// watchReadTimeout bounds one read of the history, so a connection that
// vanished is given up for another.
const watchReadTimeout = 10 * time.Second

// watcher is one Watch. It reads the history after its cursor whenever a
// change of a key with its prefix is announced, or after maxWait in case an
// announcement was lost.
type watcher struct {
	b      *Backend
	prefix string
	signal chan struct{}
}

func (w *watcher) wake() {
	select {
	case w.signal <- struct{}{}:
	default:
	}
}

// keyChanged wakes the watchers of key.
func (b *Backend) keyChanged(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for w := range b.watches {
		if strings.HasPrefix(key, w.prefix) {
			w.wake()
		}
	}
}

func (k kv) Watch(ctx context.Context, prefix string) (<-chan coord.Event, error) {
	if err := k.b.ready(); err != nil {
		return nil, err
	}
	if err := checkKey(prefix); err != nil {
		return nil, err
	}
	w := &watcher{b: k.b, prefix: prefix, signal: make(chan struct{}, 1)}
	k.b.mu.Lock()
	if k.b.state != stateStarted {
		k.b.mu.Unlock()
		return nil, coord.ErrClosed
	}
	k.b.watches[w] = struct{}{}
	k.b.mu.Unlock()
	forget := func() {
		k.b.mu.Lock()
		delete(k.b.watches, w)
		k.b.mu.Unlock()
	}
	var cursor int64
	if err := k.b.pool.QueryRow(ctx, k.b.q.sql(`SELECT kv_revision FROM {meta}`)).Scan(&cursor); err != nil {
		forget()
		return nil, k.b.fail(ctx, err)
	}
	out := make(chan coord.Event)
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(k.b.running, cancel) // Stop ends the watch, too
	go func() {
		defer close(out)
		defer forget()
		defer cancel()
		defer unhook()
		for {
			events, next, more, gap, err := w.read(ctx, cursor)
			switch {
			case err != nil && ctx.Err() != nil:
				return
			case err != nil:
				k.b.log.Warn("coordination watch read failed; retrying", "prefix", prefix, "error", err)
			case gap:
				k.b.log.Warn("coordination watch missed changes that are no longer kept, and is closed", "prefix", prefix, "revision", cursor)
				return
			default:
				for _, ev := range events {
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					}
				}
				if next > cursor {
					cursor = next
					if more {
						continue
					}
				}
			}
			wait := maxWait
			if err != nil {
				wait = time.Second
			}
			t := time.NewTimer(wait)
			select {
			case <-w.signal:
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return
			}
			t.Stop()
		}
	}()
	return out, nil
}

// read returns the changes of the watcher's keys after cursor, the revision
// it has read up to, and whether more may follow. A read that fails or runs
// out of time part way returns what it has, so that large values can't keep
// a watcher from moving on. gap reports that history after cursor has
// been pruned, so changes were missed. Every revision has a row of
// history until it is pruned, so the oldest row tells.
func (w *watcher) read(ctx context.Context, cursor int64) (events []coord.Event, next int64, more, gap bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, watchReadTimeout)
	defer cancel()
	rows, err := w.b.pool.Query(ctx, w.b.q.sql(`
WITH top AS (SELECT kv_revision AS h FROM {meta}),
	low AS (SELECT min(revision) AS m FROM {history})
SELECT top.h, low.m, c.revision, c.key, c.value, c.deleted
FROM top CROSS JOIN low LEFT JOIN LATERAL (
	SELECT revision, key, value, deleted FROM {history}
	WHERE revision > $1 AND revision <= top.h AND starts_with(key, $2)
	ORDER BY revision LIMIT $3
) c ON true`), cursor, w.prefix, watchBatch)
	if err != nil {
		return nil, 0, false, false, err
	}
	defer rows.Close()
	next = cursor
	for rows.Next() {
		var top int64
		var low, rev *int64
		var key *string
		var value []byte
		var deleted *bool
		if err := rows.Scan(&top, &low, &rev, &key, &value, &deleted); err != nil {
			return nil, 0, false, false, err
		}
		// A store that lost its last changes, in a failover or a restore,
		// counts again from below the cursor.
		if top < cursor || top > cursor && (low == nil || *low > cursor+1) {
			return nil, 0, false, true, nil
		}
		next = top
		if rev == nil {
			continue
		}
		ev := coord.Event{Type: coord.EventPut, Entry: coord.Entry{Key: *key, Value: value, Revision: uint64(*rev)}}
		if *deleted {
			ev.Type, ev.Entry.Value = coord.EventDelete, nil
		}
		events = append(events, ev)
	}
	err = rows.Err()
	if err != nil && len(events) == 0 {
		return nil, 0, false, false, err
	}
	if err != nil || len(events) == watchBatch {
		// Read on from the last one returned.
		return events, int64(events[len(events)-1].Entry.Revision), true, false, nil
	}
	return events, next, false, false, nil
}

// ---- counters ----

type counters struct{ b *Backend }

// Add counts in windows aligned to the Unix epoch on the database's clock,
// so every node agrees on when a window starts.
func (c counters) Add(ctx context.Context, key string, delta int64, window time.Duration) (int64, error) {
	if err := c.b.ready(); err != nil {
		return 0, err
	}
	if window < time.Microsecond {
		return 0, errs.New(errs.InvalidArgument, CodeInvalidArgument, "a counter's window must be at least 1µs")
	}
	var n int64
	err := c.b.pool.QueryRow(ctx, c.b.q.sql(`
INSERT INTO {counters} AS c (key, window_us, window_start, value)
SELECT $1, $3::bigint, (floor(extract(epoch FROM now()) * 1000000 / $3::bigint) * $3::bigint)::bigint, $2::bigint
ON CONFLICT (key, window_us) DO UPDATE SET
	-- A statement that began just before the row's window counts in it. One
	-- further ahead is from before the database's clock was set back.
	value = CASE WHEN c.window_start - excluded.window_start IN (0, c.window_us) THEN c.value + excluded.value ELSE excluded.value END,
	window_start = CASE WHEN c.window_start - excluded.window_start = c.window_us THEN c.window_start ELSE excluded.window_start END
RETURNING value`), storedKey(key), delta, micros(window)).Scan(&n)
	if err != nil {
		return 0, c.b.fail(ctx, err)
	}
	return n, nil
}
