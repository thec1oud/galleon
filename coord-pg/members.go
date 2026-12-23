package coordpg

import (
	"context"
	"time"

	"github.com/thec1oud/galleon/coord"
)

type membership struct{ b *Backend }

func (m membership) Self() coord.NodeID { return m.b.node }

// Members lists the nodes whose last heartbeat is younger than
// Config.FailureDetection.
func (m membership) Members(ctx context.Context) ([]coord.Member, error) {
	if err := m.b.ready(); err != nil {
		return nil, err
	}
	rows, err := m.b.pool.Query(ctx, m.b.q.sql(`SELECT node, roles FROM {members} WHERE expires_at > now() ORDER BY node`))
	if err != nil {
		return nil, m.b.fail(ctx, err)
	}
	defer rows.Close()
	var out []coord.Member
	for rows.Next() {
		var node string
		var roles []string
		if err := rows.Scan(&node, &roles); err != nil {
			return nil, m.b.fail(ctx, err)
		}
		if len(roles) == 0 {
			roles = nil
		}
		out = append(out, coord.Member{ID: coord.NodeID(node), Roles: roles})
	}
	if err := rows.Err(); err != nil {
		return nil, m.b.fail(ctx, err)
	}
	return out, nil
}

// heartbeat renews this node's membership.
func (b *Backend) heartbeat(ctx context.Context) error {
	roles := b.roles
	if roles == nil {
		roles = []string{}
	}
	_, err := b.vital.Exec(ctx, b.q.sql(`
INSERT INTO {members} (node, roles, expires_at) VALUES ($1, $2, now() + $3::bigint * interval '1 microsecond')
ON CONFLICT (node) DO UPDATE SET roles = excluded.roles, expires_at = excluded.expires_at`),
		string(b.node), roles, micros(b.cfg.FailureDetection))
	return err
}

// leave removes this node from membership.
func (b *Backend) leave(ctx context.Context) error {
	_, err := b.vital.Exec(ctx, b.q.sql(`DELETE FROM {members} WHERE node = $1`), string(b.node))
	return err
}

func (b *Backend) heartbeats(ctx context.Context) {
	defer b.loops.Done()
	t := time.NewTicker(b.cfg.Heartbeat)
	defer t.Stop()
	// Long enough for a slow database, and short enough for a second try
	// before the membership expires when a connection has vanished.
	timeout := max(b.cfg.Heartbeat, (b.cfg.FailureDetection-b.cfg.Heartbeat)/2)
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		hctx, cancel := context.WithTimeout(ctx, timeout)
		err := b.heartbeat(hctx)
		cancel()
		switch {
		case err != nil && ctx.Err() == nil && !failing:
			b.log.Warn("coordination heartbeat failed; other nodes will take this one for dead if it keeps failing",
				"error", err, "failure_detection", b.cfg.FailureDetection)
			failing = true
		case err == nil && failing:
			b.log.Info("coordination heartbeat recovered")
			failing = false
		}
	}
}

// sweepEvery is how often the sweeper looks for expired keys when it knows
// of none sooner, and pruneEvery how often it prunes what has outlived its
// use.
const (
	sweepEvery = time.Second
	pruneEvery = 30 * time.Second
	pruneBatch = 10000
)

// sweeper deletes expired keys, with their delete events, and prunes old
// history, counter windows and members.
func (b *Backend) sweeper(ctx context.Context) {
	defer b.loops.Done()
	pruned := time.Now()
	wait := time.Duration(0)
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-b.sweep:
			t.Stop()
		}
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		next, err := b.expireKeys(sctx)
		if err == nil && time.Since(pruned) >= pruneEvery {
			if err = b.prune(sctx); err == nil {
				pruned = time.Now()
			}
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			b.log.Warn("coordination sweep failed", "error", err)
		}
		wait = sweepEvery
		if next >= 0 && next < wait {
			wait = next
		}
	}
}

// prune deletes key-value history older than Config.History, counter
// windows that ended over a minute ago, and members that stopped over a
// minute ago. History goes in the order of its revisions, up to the first
// that is young enough, whatever the database's clock did between them: a
// watcher takes the oldest one left to mean that every later one is there.
//
// It deletes in batches, so one that is cut short keeps what it did, and
// the next goes on from there.
func (b *Backend) prune(ctx context.Context) error {
	const old = `window_start + window_us < (extract(epoch FROM now()) * 1000000)::bigint - 60000000`
	for _, d := range []struct {
		sql  string
		args []any
	}{
		{`
DELETE FROM {history} WHERE revision IN (
	SELECT revision FROM {history} WHERE revision < coalesce(
		(SELECT min(revision) FROM {history} WHERE at >= now() - $2::bigint * interval '1 microsecond'),
		(SELECT max(revision) + 1 FROM {history}))
	ORDER BY revision LIMIT $1)`, []any{pruneBatch, micros(b.cfg.History)}},
		// The outer condition holds again for a row counted in a new window
		// meanwhile.
		{`
DELETE FROM {counters} WHERE ` + old + ` AND (key, window_us) IN (
	SELECT key, window_us FROM {counters} WHERE ` + old + ` LIMIT $1)`, []any{pruneBatch}},
		{`
DELETE FROM {members} WHERE expires_at < now() - interval '1 minute' AND node IN (
	SELECT node FROM {members} WHERE expires_at < now() - interval '1 minute' LIMIT $1)`, []any{pruneBatch}},
	} {
		for {
			tag, err := b.pool.Exec(ctx, b.q.sql(d.sql), d.args...)
			if err != nil {
				return err
			}
			if tag.RowsAffected() < pruneBatch {
				break
			}
		}
	}
	return nil
}
