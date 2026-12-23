package coordpg

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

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
	lctx, cancel := limited(ctx)
	defer cancel()
	err := k.b.pool.QueryRow(lctx, k.b.q.sql(`SELECT value, revision FROM {kv} WHERE key = $1 AND `+live), key).Scan(&e.Value, &rev)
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
	lctx, cancel := limited(ctx)
	defer cancel()
	if err := k.b.pool.SendBatch(lctx, batch).Close(); err != nil {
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
	lctx, cancel := limited(ctx)
	defer cancel()
	if err := k.b.pool.SendBatch(lctx, batch).Close(); err != nil {
		return k.b.fail(ctx, err)
	}
	if o.IfRevision != 0 && gone == 0 {
		return coord.ErrRevisionMismatch
	}
	return nil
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
	at     place
}

// place is how far a watcher has read. A revision alone doesn't tell a store
// that was created again, or went back to an earlier state and then moved
// on, from the one it was read from: the epoch and the time its change was
// made do.
type place struct {
	epoch    string
	revision int64
	made     *time.Time // nil when the change was no longer kept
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
	if err := k.b.pool.QueryRow(ctx, k.b.q.sql(`
SELECT epoch, kv_revision, (SELECT at FROM {history} WHERE revision = kv_revision) FROM {meta}`)).
		Scan(&w.at.epoch, &w.at.revision, &w.at.made); err != nil {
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
			events, next, more, gap, err := w.read(ctx)
			switch {
			case err != nil && ctx.Err() != nil:
				return
			case err != nil:
				k.b.log.Warn("coordination watch read failed; retrying", "prefix", prefix, "error", err)
			case gap:
				k.b.log.Warn("coordination watch missed changes that are no longer kept, and is closed", "prefix", prefix, "revision", w.at.revision)
				return
			default:
				for _, ev := range events {
					select {
					case out <- ev:
					case <-ctx.Done():
						return
					}
				}
				w.at = next
				if more {
					continue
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

// read returns the changes of the watcher's keys after its place, the place
// it has read up to, and whether more may follow. A read that fails or runs
// out of time part way returns what it has, so that large values can't keep
// a watcher from moving on. gap reports that changes may have been missed:
// history after the place has been pruned, or the store isn't the one the
// place is in. Every revision has a row of history until it is pruned, so
// the oldest row tells the first.
func (w *watcher) read(ctx context.Context) (events []coord.Event, next place, more, gap bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, watchReadTimeout)
	defer cancel()
	from := w.at
	rows, err := w.b.pool.Query(ctx, w.b.q.sql(`
WITH top AS (SELECT epoch, kv_revision AS h FROM {meta})
SELECT top.epoch, top.h,
	(SELECT at FROM {history} WHERE revision = top.h),
	(SELECT min(revision) FROM {history}),
	(SELECT at FROM {history} WHERE revision = $1),
	c.revision, c.key, c.value, c.deleted, c.at
FROM top LEFT JOIN LATERAL (
	SELECT revision, key, value, deleted, at FROM {history}
	WHERE revision > $1 AND revision <= top.h AND starts_with(key, $2)
	ORDER BY revision LIMIT $3
) c ON true`), from.revision, w.prefix, watchBatch)
	if err != nil {
		return nil, from, false, false, err
	}
	defer rows.Close()
	last := from // the last event's
	for rows.Next() {
		var top place
		var low, rev *int64
		var fromMade, made *time.Time
		var key *string
		var value []byte
		var deleted *bool
		if err := rows.Scan(&top.epoch, &top.revision, &top.made, &low, &fromMade, &rev, &key, &value, &deleted, &made); err != nil {
			return nil, from, false, false, err
		}
		switch {
		case top.epoch != from.epoch, top.revision < from.revision,
			// The change at the place is another, or is back after it was pruned.
			fromMade != nil && (from.made == nil || !fromMade.Equal(*from.made)),
			top.revision > from.revision && (low == nil || *low > from.revision+1):
			return nil, from, false, true, nil
		}
		next = top
		if top.revision == from.revision {
			next.made = from.made // which may be pruned by now
		}
		if rev == nil {
			continue
		}
		ev := coord.Event{Type: coord.EventPut, Entry: coord.Entry{Key: *key, Value: value, Revision: uint64(*rev)}}
		if *deleted {
			ev.Type, ev.Entry.Value = coord.EventDelete, nil
		}
		events = append(events, ev)
		last = place{epoch: top.epoch, revision: *rev, made: made}
	}
	err = rows.Err()
	if err != nil && len(events) == 0 {
		return nil, from, false, false, err
	}
	if err != nil || len(events) == watchBatch {
		return events, last, true, false, nil // read on from the last one
	}
	return events, next, false, false, nil
}

// ---- counters ----

type counters struct{ b *Backend }

// tallyKey is one counter, and tally the counts of it that wait for the
// statement now running to end. They then go in one statement together, so
// a flood of calls on one key takes one connection, and waits for about two
// statements rather than for its turn at the counter's row.
type tallyKey struct {
	key    string
	window int64 // in microseconds
}

type tally struct{ waiting []*count }

type count struct {
	delta int64
	done  chan struct{} // closed once total or err is set
	total int64
	err   error
}

// countTimeout bounds one statement of a tally.
const countTimeout = 5 * time.Second

// Add counts in windows aligned to the Unix epoch on the database's clock,
// so every node agrees on when a window starts. A count whose ctx ends while
// it waits may still be added.
func (c counters) Add(ctx context.Context, key string, delta int64, window time.Duration) (int64, error) {
	if err := c.b.ready(); err != nil {
		return 0, err
	}
	if window < time.Microsecond {
		return 0, errs.New(errs.InvalidArgument, CodeInvalidArgument, "a counter's window must be at least 1µs")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	n := &count{delta: delta, done: make(chan struct{})}
	if !c.b.tally(tallyKey{storedKey(key), micros(window)}, n) {
		return 0, coord.ErrClosed
	}
	select {
	case <-n.done:
		return n.total, n.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// tally has n counted, after the statement now running for its key, if there
// is one. It reports false if the backend has stopped.
func (b *Backend) tally(k tallyKey, n *count) bool {
	b.tallyMu.Lock()
	defer b.tallyMu.Unlock()
	if t := b.tallies[k]; t != nil {
		t.waiting = append(t.waiting, n)
		return true
	}
	if !b.begin() {
		return false
	}
	t := &tally{waiting: []*count{n}}
	b.tallies[k] = t
	go func() {
		defer b.loops.Done()
		for {
			b.tallyMu.Lock()
			counts := t.waiting
			t.waiting = nil
			if len(counts) == 0 {
				delete(b.tallies, k)
				b.tallyMu.Unlock()
				return
			}
			b.tallyMu.Unlock()
			for len(counts) > 0 {
				n := fitting(counts)
				b.count(k, counts[:n])
				counts = counts[n:]
			}
		}
	}()
	return true
}

// fitting is how many of counts, from the first, can go in one statement:
// those whose sizes add up to well under the largest total, so neither their
// sum nor any total on the way to it overflows. The first always can.
func fitting(counts []*count) int {
	const most = math.MaxInt64 / 4
	var size int64
	for i, n := range counts {
		if n.delta > most || n.delta < -most || size > most {
			return max(i, 1)
		}
		size += max(n.delta, -n.delta)
	}
	return len(counts)
}

// count adds counts to a counter in one statement, and gives each the total
// it would have had if they had gone one by one.
func (b *Backend) count(k tallyKey, counts []*count) {
	var sum, total int64
	for _, n := range counts {
		sum += n.delta
	}
	ctx, cancel := context.WithTimeout(b.running, countTimeout)
	defer cancel()
	err := b.pool.QueryRow(ctx, b.q.sql(add), k.key, sum, k.window).Scan(&total)
	var pe *pgconn.PgError
	if len(counts) > 1 && errors.As(err, &pe) && pe.Code == "22003" { // out of range
		// Some may fit by themselves.
		for _, n := range counts {
			b.count(k, []*count{n})
		}
		return
	}
	if err != nil {
		if b.closed() {
			err = coord.ErrClosed
		} else {
			err = classify(context.Background(), err)
		}
	}
	total -= sum
	for _, n := range counts {
		total += n.delta
		n.total, n.err = total, err
		if err != nil {
			n.total = 0
		}
		close(n.done)
	}
}

// current is whether a counter's row is of the window to count in.
const current = `c.window_start >= excluded.window_start AND c.window_start - c.window_us <= extract(epoch FROM clock_timestamp()) * 1000000`

const add = `
INSERT INTO {counters} AS c (key, window_us, window_start, value)
SELECT $1, $3::bigint, (floor(extract(epoch FROM now()) * 1000000 / $3::bigint) * $3::bigint)::bigint, $2::bigint
ON CONFLICT (key, window_us) DO UPDATE SET
	-- A statement that waited may have begun in a window before the row's,
	-- and counts in the row's. A row over a window ahead of the clock is from
	-- before the database's clock was set back, and starts afresh.
	value = CASE WHEN ` + current + ` THEN c.value + excluded.value ELSE excluded.value END,
	window_start = CASE WHEN ` + current + ` THEN c.window_start ELSE excluded.window_start END
RETURNING value`
