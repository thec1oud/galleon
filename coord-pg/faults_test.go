package coordpg_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thec1oud/galleon"
	"github.com/thec1oud/galleon/coord"
	coordpg "github.com/thec1oud/galleon/coord-pg"
	"github.com/thec1oud/galleon/errs"
	"github.com/thec1oud/galleon/testkit"
)

func table(schema, name string) string { return pgx.Identifier{schema, name}.Sanitize() }

// lockRow holds a lock on a lease's row until the test ends, or unlock is
// called, so every statement on the row hangs.
func lockRow(t *testing.T, schema, key string) (unlock func()) {
	t.Helper()
	tx, err := sharedPool(t).Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	unlock = sync.OnceFunc(func() { _ = tx.Rollback(context.Background()) })
	t.Cleanup(unlock)
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "leases")+` WHERE key = $1 FOR UPDATE`, key); err != nil {
		t.Fatal(err)
	}
	return unlock
}

// A Release whose statement hangs can't keep Lost open past the lease's
// deadline.
func TestLostClosesByTheDeadlineWhenReleaseHangs(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	start := time.Now()
	const ttl = time.Second
	l, ok, err := b.Locks().TryAcquire(ctx(t), "k", ttl)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	unlock := lockRow(t, schema, "k")
	released := make(chan error, 1)
	go func() { released <- l.Release(context.Background()) }()
	select {
	case <-l.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("Lost stayed open while Release hung")
	}
	if d := time.Since(start); d > ttl+200*time.Millisecond {
		t.Fatalf("Lost closed after %s, with a TTL of %s", d, ttl)
	}
	unlock()
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// Of two renewals at once, the one that began first can't shorten the
// lease the other extended.
func TestRenewNeverShortensALease(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	l, ok, err := b.Locks().TryAcquire(ctx(t), "k", time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "leases")+` SET expires_at = now() + interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	if err := l.Renew(ctx(t)); err != nil {
		t.Fatal(err)
	}
	var kept bool
	err = sharedPool(t).QueryRow(ctx(t), `SELECT expires_at > now() + interval '30 minutes' FROM `+table(schema, "leases")).Scan(&kept)
	if err != nil || !kept {
		t.Fatalf("the later expiry was kept: %v %v", kept, err)
	}
}

// Stop ends every wait at once, also on a pool that stays open, and
// nothing begun after it is left running.
func TestStopEndsEveryWait(t *testing.T) {
	schema := store(t)
	holder, b := node(t, schema), node(t, schema)
	if _, ok, err := holder.Locks().TryAcquire(ctx(t), "held", time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	waited := make(chan error, 1)
	go func() {
		_, err := b.Locks().Acquire(context.Background(), "held", time.Minute)
		waited <- err
	}()
	leaders := b.Leader("e").Observe(context.Background())
	unread := b.Leader("e").Observe(context.Background())
	events, err := b.KV().Watch(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := b.PubSub().Subscribe(context.Background(), "topic")
	if err != nil {
		t.Fatal(err)
	}
	if id := <-leaders; id != "" {
		t.Fatalf("leader %q", id)
	}
	time.Sleep(100 * time.Millisecond) // for Acquire to be waiting
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	soon := time.After(2 * time.Second)
	select {
	case err := <-waited:
		if !errors.Is(err, coord.ErrClosed) {
			t.Fatalf("a waiting Acquire = %v", err)
		}
	case <-soon:
		t.Fatal("Acquire still waits")
	}
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("an event")
		}
	case <-soon:
		t.Fatal("the watch is still open")
	}
	select {
	case _, ok := <-sub.C():
		if ok {
			t.Fatal("a message")
		}
	case <-soon:
		t.Fatal("the subscription is still open")
	}
	select {
	case _, ok := <-leaders:
		if ok {
			t.Fatal("a leader")
		}
	case <-soon:
		t.Fatal("the observer is still open")
	}
	for { // its first value may have been on offer
		select {
		case _, ok := <-unread:
			if ok {
				continue
			}
		case <-soon:
			t.Fatal("an observer that wasn't read is still open")
		}
		break
	}
}

// A subscription made as the topic's last one closes still receives: the
// listener may be about to stop listening on the topic.
func TestASubscriptionMadeAsAnotherClosesReceives(t *testing.T) {
	b := node(t, store(t))
	for i := range 200 {
		old, err := b.PubSub().Subscribe(ctx(t), "topic")
		if err != nil {
			t.Fatal(err)
		}
		_ = old.Close()
		time.Sleep(time.Duration(i%20) * 20 * time.Microsecond)
		s, err := b.PubSub().Subscribe(ctx(t), "topic")
		if err != nil {
			t.Fatal(err)
		}
		if err := b.PubSub().Publish(ctx(t), "topic", []byte("hi")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-s.C():
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: the subscription receives nothing", i)
		}
		_ = s.Close()
	}
}

// History is pruned in the order of its revisions, so a change stamped
// earlier than the one before it doesn't leave a hole that a watcher can't
// see.
func TestPruningLeavesNoHole(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	for i := range 4 {
		if _, err := b.KV().Put(ctx(t), fmt.Sprint("k", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	// 1 and 3 are old, and 2, between them, isn't.
	if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "kv_history")+` SET at = now() - interval '1 day' WHERE revision IN (1, 3)`); err != nil {
		t.Fatal(err)
	}
	if err := b.Prune(ctx(t)); err != nil {
		t.Fatal(err)
	}
	left := func() string {
		var s string
		if err := sharedPool(t).QueryRow(ctx(t), `SELECT coalesce(string_agg(revision::text, ',' ORDER BY revision), '') FROM `+table(schema, "kv_history")).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := left(); got != "2,3,4" {
		t.Fatalf("revisions left: %s, want 2,3,4", got)
	}
	if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "kv_history")+` SET at = now() - interval '1 day'`); err != nil {
		t.Fatal(err)
	}
	if err := b.Prune(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if got := left(); got != "" {
		t.Fatalf("revisions left: %s, want none", got)
	}
}

// Lock and counter keys can come from a caller, as a rate limit's does, so
// one PostgreSQL can't store still counts and still locks. A key-value key
// is refused as the caller's mistake, not as an outage.
func TestKeysPostgresCannotStore(t *testing.T) {
	b := node(t, store(t))
	for name, key := range map[string]string{
		"not UTF-8": "ip/\xff\xfe", "with a NUL": "ip/\x00", "long": "ip/" + randomText(20000),
	} {
		t.Run(name, func(t *testing.T) {
			for want := int64(1); want <= 2; want++ {
				if n, err := b.Counters().Add(ctx(t), key, 1, time.Hour); err != nil || n != want {
					t.Fatalf("Add = %d, %v, want %d", n, err, want)
				}
			}
			l, ok, err := b.Locks().TryAcquire(ctx(t), key, time.Minute)
			if err != nil || !ok || l.Key() != key {
				t.Fatalf("TryAcquire: %v %v", ok, err)
			}
			if _, ok, err := b.Locks().TryAcquire(ctx(t), key, time.Minute); err != nil || ok {
				t.Fatalf("TryAcquire of a held key: %v %v", ok, err)
			}
			if err := l.Renew(ctx(t)); err != nil {
				t.Fatal(err)
			}
			if err := l.Release(ctx(t)); err != nil {
				t.Fatal(err)
			}
			invalid := errs.New(errs.InvalidArgument, coordpg.CodeInvalidArgument, "")
			if _, err := b.KV().Put(ctx(t), key, nil); !errors.Is(err, invalid) {
				t.Errorf("Put = %v", err)
			}
			if _, err := b.KV().Get(ctx(t), key); !errors.Is(err, invalid) {
				t.Errorf("Get = %v", err)
			}
			if err := b.KV().Delete(ctx(t), key); !errors.Is(err, invalid) {
				t.Errorf("Delete = %v", err)
			}
			if _, err := b.KV().Watch(ctx(t), key); !errors.Is(err, invalid) {
				t.Errorf("Watch = %v", err)
			}
		})
	}
	// The longest key fits every index and a notification.
	if _, err := b.KV().Put(ctx(t), randomText(2048), nil); err != nil {
		t.Fatal(err)
	}
}

// randomText is n characters that don't compress.
func randomText(n int) string {
	var s strings.Builder
	x := uint64(88172645463325252)
	for s.Len() < n {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		s.WriteByte('0' + byte(x%75))
	}
	return s.String()
}

// A role that owns its schema, but can't create one, can install in it.
func TestInstallInASchemaMadeBeforehand(t *testing.T) {
	schema := store(t)
	role := schema + "_role"
	p := sharedPool(t)
	quoted, quotedRole := pgx.Identifier{schema}.Sanitize(), pgx.Identifier{role}.Sanitize()
	for _, q := range []string{`CREATE ROLE ` + quotedRole, `CREATE SCHEMA ` + quoted + ` AUTHORIZATION ` + quotedRole} {
		if _, err := p.Exec(ctx(t), q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = p.Exec(context.Background(), `DROP SCHEMA `+quoted+` CASCADE`)
		_, _ = p.Exec(context.Background(), `DROP ROLE `+quotedRole)
	})
	cfg := p.Config()
	cfg.ConnConfig.RuntimeParams["role"] = role
	limited, err := pgxpool.NewWithConfig(ctx(t), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(limited.Close) // before the role is dropped
	node(t, schema, coordpg.UsePool(limited))
}

// proxy forwards connections to the test database, each chunk after delay.
// Those it drops stay open and forward nothing, as over a network that
// loses packets, while new ones work. While it is down, it closes every
// connection.
type proxy struct {
	dsn   string
	delay time.Duration

	mu    sync.Mutex
	cut   chan struct{}
	down  bool
	conns []net.Conn
}

func newProxy(t *testing.T, delay time.Duration) *proxy {
	t.Helper()
	u, err := url.Parse(testkit.PackageDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	target := u.Host
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	u.Host = ln.Addr().String()
	p := &proxy{dsn: u.String(), delay: delay, cut: make(chan struct{})}
	pipe := func(dst, src net.Conn, cut chan struct{}) {
		defer dst.Close()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			select {
			case <-cut:
				_, _ = io.Copy(io.Discard, src) // until the client gives up
				return
			default:
			}
			if err != nil {
				return
			}
			time.Sleep(p.delay)
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			p.mu.Lock()
			cut, down := p.cut, p.down
			p.conns = append(p.conns, c, s)
			p.mu.Unlock()
			if down {
				c.Close()
				s.Close()
				continue
			}
			go pipe(s, c, cut)
			go pipe(c, s, cut)
		}
	}()
	return p
}

// drop cuts the connections made so far.
func (p *proxy) drop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	close(p.cut)
	p.cut = make(chan struct{})
}

// setDown closes every connection and refuses new ones, or takes them again.
func (p *proxy) setDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down = down
	for _, c := range p.conns {
		c.Close()
	}
	p.conns = nil
}

// A listening connection whose other end vanished gives its reader no
// error: the listener finds out by itself, and connects again.
func TestTheListenerNoticesASilentConnection(t *testing.T) {
	schema := store(t)
	p := newProxy(t, 0)
	a := node(t, schema)
	b := coordpg.New(coordpg.WithListenCheck(200*time.Millisecond),
		coordpg.WithConfig(coordpg.Config{DSN: p.dsn, Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = b.Stop(c) // the pool's own connections may be cut, too
	})
	sub, err := b.PubSub().Subscribe(ctx(t), "topic")
	if err != nil {
		t.Fatal(err)
	}
	p.drop()
	deadline := time.After(10 * time.Second)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-sub.C():
			return
		case <-tick.C:
			_ = a.PubSub().Publish(ctx(t), "topic", []byte("hi"))
		case <-deadline:
			t.Fatal("the listener never noticed")
		}
	}
}

// Statements on connections that vanished are given up, so that calls without
// a deadline neither hang nor keep leases from being renewed.
func TestCallsOnVanishedConnectionsAreGivenUp(t *testing.T) {
	schema := store(t)
	p := newProxy(t, 0)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: p.dsn, Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	l, _, err := b.Locks().TryAcquire(ctx(t), "k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	p.drop()
	unavailable := errs.New(errs.Unavailable, coordpg.CodeUnavailable, "")
	var wg sync.WaitGroup
	for name, call := range map[string]func() error{
		"Put":     func() error { _, err := b.KV().Put(context.Background(), "k", nil); return err },
		"Publish": func() error { return b.PubSub().Publish(context.Background(), "t", nil) },
		"TryAcquire": func() error {
			_, _, err := b.Locks().TryAcquire(context.Background(), "other", time.Minute)
			return err
		},
		"Renew": func() error { return l.Renew(context.Background()) },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			// Some find a connection made since.
			if err := call(); err != nil && !errors.Is(err, unavailable) {
				t.Errorf("%s = %v", name, err)
			}
			if d := time.Since(start); d > 14*time.Second {
				t.Errorf("%s took %s", name, d)
			}
		}()
	}
	wg.Wait()
	if err := l.Renew(ctx(t)); err != nil {
		t.Fatalf("Renew on new connections = %v", err)
	}
}

// Stop on a database that no longer answers returns when its context ends.
func TestStopHonoursItsContextWhenTheDatabaseIsGone(t *testing.T) {
	p := newProxy(t, 0)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: p.dsn, Schema: store(t)}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := b.Locks().TryAcquire(ctx(t), "k", time.Minute); err != nil || !ok {
		t.Fatal(ok, err)
	}
	p.drop()
	go func() { _, _ = b.KV().Get(context.Background(), "k") }() // holds a connection
	time.Sleep(50 * time.Millisecond)
	c, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := b.Stop(c)
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("Stop took %s, and returned %v", time.Since(start), err)
	}
}

// A waiting Acquire outlasts an outage of the database.
func TestAcquireWaitsThroughAnOutage(t *testing.T) {
	schema := store(t)
	p := newProxy(t, 0)
	holder := node(t, schema)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: p.dsn, Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	held, ok, err := holder.Locks().TryAcquire(ctx(t), "k", time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	got := make(chan error, 1)
	waitCtx := ctx(t)
	go func() {
		_, err := b.Locks().Acquire(waitCtx, "k", time.Minute)
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	p.setDown(true)
	// Longer than maxWait, so the waiter asks during the outage.
	select {
	case err := <-got:
		t.Fatalf("Acquire during the outage = %v", err)
	case <-time.After(6 * time.Second):
	}
	if err := held.Release(ctx(t)); err != nil {
		t.Fatal(err)
	}
	p.setDown(false)
	if err := <-got; err != nil {
		t.Fatalf("Acquire after the outage = %v", err)
	}
}

// Acquire doesn't return a lease whose TTL is shorter than the way back,
// nor hammer the database for one.
func TestAcquireOnASlowNetworkNeverReturnsAnExpiredLease(t *testing.T) {
	schema := store(t)
	p := newProxy(t, 30*time.Millisecond)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: p.dsn, Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	c, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if l, err := b.Locks().Acquire(c, "k", 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire = %v, %v", l, err)
	}
	var token int
	if err := sharedPool(t).QueryRow(ctx(t), `SELECT token FROM `+table(schema, "leases")).Scan(&token); err != nil {
		t.Fatal(err)
	}
	if token > 3 {
		t.Fatalf("asked %d times in 1.5s", token)
	}
}

// A Release that fails still frees the key, in the background, and doesn't
// report success before it has.
func TestAFailedReleaseStillFreesTheKey(t *testing.T) {
	schema := store(t)
	a, b := node(t, schema), node(t, schema)
	l, ok, err := a.Locks().TryAcquire(ctx(t), "k", time.Hour)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	unlock := lockRow(t, schema, "k")
	for range 2 {
		c, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := l.Release(c)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Release while the row is locked = %v", err)
		}
	}
	unlock()
	c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if _, err := b.Locks().Acquire(c, "k", time.Second); err != nil {
		t.Fatalf("the key wasn't freed: %v", err)
	}
	if err := l.Release(ctx(t)); err != nil {
		t.Fatalf("Release of a freed lease = %v", err)
	}
}

// A lock granted while the backend stops is given back before its pool
// closes.
func TestAGrantDuringStopIsGivenBack(t *testing.T) {
	schema := store(t)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: testkit.PackageDSN(t), Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	l, ok, err := b.Locks().TryAcquire(ctx(t), "k", time.Hour)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := l.Release(ctx(t)); err != nil {
		t.Fatal(err)
	}
	unlock := lockRow(t, schema, "k")
	granting, stopped := make(chan error, 1), make(chan error, 1)
	go func() {
		_, _, err := b.Locks().TryAcquire(context.Background(), "k", time.Hour)
		granting <- err
	}()
	time.Sleep(100 * time.Millisecond) // for the grant to wait on the row
	go func() { stopped <- b.Close() }()
	time.Sleep(100 * time.Millisecond)
	unlock()
	if err := <-granting; !errors.Is(err, coord.ErrClosed) {
		t.Fatalf("TryAcquire during Stop = %v", err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if _, ok, err := node(t, schema).Locks().TryAcquire(ctx(t), "k", time.Second); err != nil || !ok {
		t.Fatalf("the key is still held after Stop: %v %v", ok, err)
	}
}

// More expired keys than one batch are all deleted, with an event each.
func TestManyKeysExpireTogether(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	events, err := b.KV().Watch(ctx(t), "k")
	if err != nil {
		t.Fatal(err)
	}
	const n = 2500
	if _, err := sharedPool(t).Exec(ctx(t), `INSERT INTO `+table(schema, "kv")+` (key, value, revision, expires_at)
		SELECT 'k' || i, '', 0, now() FROM generate_series(1, $1::int) i`, n); err != nil {
		t.Fatal(err)
	}
	last := uint64(0)
	timeout := time.After(15 * time.Second)
	for i := range n {
		select {
		case ev := <-events:
			if ev.Type != coord.EventDelete || ev.Entry.Revision != last+1 {
				t.Fatalf("event %d: %+v after revision %d", i, ev, last)
			}
			last = ev.Entry.Revision
		case <-timeout:
			t.Fatalf("%d of %d keys expired", i, n)
		}
	}
}

func TestPruneDropsOldWindowsAndMembers(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	if _, err := b.Counters().Add(ctx(t), "live", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	p := sharedPool(t)
	for _, q := range []string{
		`INSERT INTO ` + table(schema, "counters") + ` VALUES ('old', 1000000, 0, 1)`,
		`INSERT INTO ` + table(schema, "members") + ` VALUES ('gone', '{}', now() - interval '1 hour')`,
	} {
		if _, err := p.Exec(ctx(t), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Prune(ctx(t)); err != nil {
		t.Fatal(err)
	}
	var counters, members string
	if err := p.QueryRow(ctx(t), `SELECT (SELECT string_agg(key, ',') FROM `+table(schema, "counters")+`), (SELECT string_agg(node, ',') FROM `+table(schema, "members")+`)`).
		Scan(&counters, &members); err != nil {
		t.Fatal(err)
	}
	if counters != "live" || members != string(b.Membership().Self()) {
		t.Fatalf("left counters %q and members %q", counters, members)
	}
}

// Lost is closed by the time another node holds the key, whether the lease
// was released or ran out.
func TestLostIsClosedBeforeTheKeyIsTaken(t *testing.T) {
	schema := store(t)
	a, b := node(t, schema), node(t, schema)
	for i := range 20 {
		ttl := time.Minute
		if i%2 == 0 {
			ttl = 50 * time.Millisecond // not renewed
		}
		l, err := a.Locks().Acquire(ctx(t), "k", ttl)
		if err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			go func() { _ = l.Release(context.Background()) }()
		}
		next, err := b.Locks().Acquire(ctx(t), "k", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-l.Lost():
		default:
			t.Fatalf("round %d: another node holds the key, and Lost is open", i)
		}
		if err := next.Release(ctx(t)); err != nil {
			t.Fatal(err)
		}
	}
}

// A malformed DSN fails boot without repeating any of it.
func TestAMalformedDSNKeepsItsPassword(t *testing.T) {
	const dsn = "host=db user=app password = s3cr3t port=x"
	_, err := galleon.New(galleon.Coordination(coordpg.New()),
		galleon.ConfigJSON(fmt.Appendf(nil, `{"coord_pg": {"dsn": %q}}`, dsn)))
	if err == nil || !strings.Contains(err.Error(), "dsn can't be parsed") || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("New = %v", err)
	}
	err = coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: dsn})).Start(ctx(t))
	if err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Fatalf("Start = %v", err)
	}
}

// A key written again after it expired is seen deleted first, whether or
// not the sweeper came by in between.
func TestAnExpiredKeyWrittenAgainIsSeenDeleted(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	events, err := b.KV().Watch(ctx(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedPool(t).Exec(ctx(t), `INSERT INTO `+table(schema, "kv")+` VALUES ('k', 'old', 0, now())`); err != nil {
		t.Fatal(err)
	}
	rev, err := b.KV().Put(ctx(t), "k", []byte("new"), coord.IfAbsent())
	if err != nil || rev != 2 {
		t.Fatalf("Put = %d, %v, want revision 2, after the delete's", rev, err)
	}
	for i, want := range []coord.EventType{coord.EventDelete, coord.EventPut} {
		select {
		case ev := <-events:
			if ev.Type != want || ev.Entry.Revision != uint64(i+1) {
				t.Fatalf("event %d: %+v", i, ev)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("event %d is missing", i)
		}
	}
}

// A lease that can't be released keeps neither the others held nor the
// node in membership.
func TestStopReleasesWhatItCan(t *testing.T) {
	schema := store(t)
	a := node(t, schema)
	b := coordpg.New(coordpg.UsePool(sharedPool(t)), coordpg.WithConfig(coordpg.Config{Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	const n = 6
	for i := range n {
		if _, ok, err := b.Locks().TryAcquire(ctx(t), fmt.Sprint("k", i), time.Hour); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	lockRow(t, schema, "k0")
	c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := b.Stop(c); err == nil || !strings.Contains(err.Error(), `"k0"`) {
		t.Fatalf("Stop = %v, want it to name the lease it couldn't release", err)
	}
	for i := 1; i < n; i++ {
		if _, ok, err := a.Locks().TryAcquire(ctx(t), fmt.Sprint("k", i), time.Minute); err != nil || !ok {
			t.Fatalf("k%d is still held: %v", i, err)
		}
	}
	members, err := a.Membership().Members(ctx(t))
	if err != nil || len(members) != 1 {
		t.Fatalf("members after Stop: %v %v", members, err)
	}
}

// A grant whose caller gave up while it waited in the database doesn't
// keep the key.
func TestACancelledGrantDoesNotKeepTheKey(t *testing.T) {
	schema := store(t)
	a, b := node(t, schema), node(t, schema)
	l, _, err := a.Locks().TryAcquire(ctx(t), "k", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Release(ctx(t)); err != nil {
		t.Fatal(err)
	}
	unlock := lockRow(t, schema, "k")
	c, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	time.AfterFunc(100*time.Millisecond, unlock) // as the caller gives up
	l, ok, err := a.Locks().TryAcquire(c, "k", time.Hour)
	if ok {
		if err := l.Release(ctx(t)); err != nil {
			t.Fatal(err)
		}
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := b.Locks().Acquire(ctx(t), "k", time.Minute); err != nil {
		t.Fatalf("the key is still held: %v", err)
	}
}

// A node listens again on all of its topics after its connection drops.
func TestManyTopicsSurviveAReconnect(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	subs := make([]coord.Subscription, 450)
	var wg sync.WaitGroup
	for i := range subs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := b.PubSub().Subscribe(ctx(t), fmt.Sprint("t", i))
			if err != nil {
				t.Error(err)
				return
			}
			subs[i] = s
		}()
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	terminateListeners(t, schema)
	for _, i := range []int{0, 220, 449} {
		deadline := time.After(10 * time.Second)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
	wait:
		for {
			select {
			case <-subs[i].C():
				break wait
			case <-tick.C:
				_ = b.PubSub().Publish(ctx(t), fmt.Sprint("t", i), nil)
			case <-deadline:
				t.Fatalf("topic %d receives nothing", i)
			}
		}
	}
}

// A node that runs on while the schema is dropped and created again reports
// the new store's epoch with the new store's tokens.
func TestALeaseReportsTheEpochItsTokenIsFrom(t *testing.T) {
	schema := store(t)
	a := node(t, schema)
	old, _, err := a.Locks().TryAcquire(ctx(t), "k", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedPool(t).Exec(ctx(t), `DROP SCHEMA `+pgx.Identifier{schema}.Sanitize()+` CASCADE`); err != nil {
		t.Fatal(err)
	}
	b := node(t, schema)
	la, ok, err := a.Locks().TryAcquire(ctx(t), "a", time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	lb, ok, err := b.Locks().TryAcquire(ctx(t), "b", time.Minute)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if la.Epoch() != lb.Epoch() || la.Epoch() == old.Epoch() {
		t.Fatalf("epochs %q and %q, and %q before", la.Epoch(), lb.Epoch(), old.Epoch())
	}
}

// A key's TTL starts when it is written, not when its write began to wait;
// and while writes wait, leases are still renewed.
func TestWritesThatWaitForTheStore(t *testing.T) {
	schema := store(t)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: testkit.PackageDSN(t), Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	l, _, err := b.Locks().TryAcquire(ctx(t), "lease", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := sharedPool(t).Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "meta")+` FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	const writers = 64
	done := make(chan error, writers)
	writeCtx := ctx(t)
	for i := range writers {
		go func() {
			_, err := b.KV().Put(writeCtx, fmt.Sprint("k", i), nil, coord.WithTTL(500*time.Millisecond))
			if err == nil {
				_, err = b.KV().Get(writeCtx, fmt.Sprint("k", i))
			}
			done <- err
		}()
	}
	time.Sleep(700 * time.Millisecond)
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.Renew(rctx); err != nil {
		t.Fatalf("Renew while writes wait = %v", err)
	}
	if err := tx.Rollback(ctx(t)); err != nil {
		t.Fatal(err)
	}
	for range writers {
		if err := <-done; err != nil {
			t.Fatalf("a key with a TTL of 500ms, right after its Put: %v", err)
		}
	}
}

// A pool whose isolation would fail writes that should wait is refused, and
// one the backend opens itself isn't left with it.
func TestIsolation(t *testing.T) {
	cfg := sharedPool(t).Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "serializable"
	p, err := pgxpool.NewWithConfig(ctx(t), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	err = coordpg.New(coordpg.UsePool(p), coordpg.WithConfig(coordpg.Config{Schema: store(t)})).Start(ctx(t))
	if !errors.Is(err, errs.New(errs.FailedPrecondition, coordpg.CodeIsolation, "")) {
		t.Fatalf("Start = %v", err)
	}
	u, err := url.Parse(testkit.PackageDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("default_transaction_isolation", "serializable")
	u.RawQuery = q.Encode()
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: u.String(), Schema: store(t)}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
}

// Calls that wait in the database can take the whole pool, and leases are
// still renewed.
func TestAFullPoolStillRenewsLeases(t *testing.T) {
	u, err := url.Parse(testkit.PackageDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("pool_max_conns", "1")
	u.RawQuery = q.Encode()
	schema := store(t)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: u.String(), Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	l, _, err := b.Locks().TryAcquire(ctx(t), "lease", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Counters().Add(ctx(t), "k", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	// A key that has expired has the sweeper wait, too.
	if _, err := sharedPool(t).Exec(ctx(t), `INSERT INTO `+table(schema, "kv")+` VALUES ('old', '', 0, now())`); err != nil {
		t.Fatal(err)
	}
	tx, err := sharedPool(t).Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "meta")+`, `+table(schema, "counters")+` FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	waiting := ctx(t)
	go func() { _, _ = b.KV().Put(waiting, "k", nil) }()
	go func() { _, _ = b.Counters().Add(waiting, "k", 1, time.Hour) }()
	time.Sleep(1200 * time.Millisecond) // for the sweeper's turn, too
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.Renew(rctx); err != nil {
		t.Fatalf("Renew while the store is locked = %v", err)
	}
}

// A store that went back in time, as after a restore, closes its watchers.
func TestAWatcherAheadOfTheStoreIsClosed(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "meta")+` SET kv_revision = 100`); err != nil {
		t.Fatal(err)
	}
	events, err := b.KV().Watch(ctx(t), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "meta")+` SET kv_revision = 40`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.KV().Put(ctx(t), "k", nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ev, ok := <-events:
		if ok {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch stayed open")
	}
}

// A counter stamped far in the future, by a clock since set back, doesn't
// go on counting there.
func TestACounterSurvivesTheClockBeingSetBack(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	add := func(want int64) {
		t.Helper()
		if n, err := b.Counters().Add(ctx(t), "k", 1, time.Hour); err != nil || n != want {
			t.Fatalf("Add = %d, %v, want %d", n, err, want)
		}
	}
	shift := func(hours int) {
		t.Helper()
		if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "counters")+` SET window_start = window_start + $1::bigint * 3600000000`, hours); err != nil {
			t.Fatal(err)
		}
	}
	add(1)
	add(2)
	shift(1) // the clock was set back by a moment, over a window's start
	add(3)
	shift(4)
	add(1)
	add(2)
	shift(-1) // the window before
	add(1)
}

// A count that waited while its counter moved on by several windows counts
// in the counter's window, rather than undo it.
func TestACountThatWaitedKeepsTheNewerWindow(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	const window = 100 * time.Millisecond
	if _, err := b.Counters().Add(ctx(t), "k", 1, window); err != nil {
		t.Fatal(err)
	}
	tx, err := sharedPool(t).Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "counters")+` FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	total := make(chan int64, 1)
	addCtx := ctx(t)
	go func() {
		n, err := b.Counters().Add(addCtx, "k", 1, window)
		if err != nil {
			t.Error(err)
		}
		total <- n
	}()
	time.Sleep(5 * window)
	if _, err := tx.Exec(ctx(t), `UPDATE `+table(schema, "counters")+`
		SET value = 100, window_start = (floor(extract(epoch FROM clock_timestamp()) * 10) * 100000)::bigint`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if n := <-total; n != 101 {
		t.Fatalf("total %d, want 101", n)
	}
}

// Counts that go in one statement fail one by one.
func TestACountOutOfRangeFailsAlone(t *testing.T) {
	schema := store(t)
	b := node(t, schema)
	if _, err := b.Counters().Add(ctx(t), "k", math.MaxInt64-10, time.Hour); err != nil {
		t.Fatal(err)
	}
	tx, err := sharedPool(t).Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "counters")+` FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	deltas := []int64{1, 1, 100, math.MaxInt64, 1} // the first holds the statement
	failed := make(chan int64, len(deltas))
	addCtx := ctx(t)
	for i, d := range deltas {
		go func() {
			if _, err := b.Counters().Add(addCtx, "k", d, time.Hour); err != nil {
				failed <- d
			} else {
				failed <- 0
			}
		}()
		if i == 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if err := tx.Rollback(ctx(t)); err != nil {
		t.Fatal(err)
	}
	got := map[int64]int{}
	for range deltas {
		got[<-failed]++
	}
	if got[0] != 3 || got[100] != 1 || got[math.MaxInt64] != 1 {
		t.Fatalf("failures by delta, 0 for none: %v", got)
	}
}

// A flood on one counter takes few connections and few statements: every
// call gets a total of its own, promptly, and leases are still renewed.
func TestAFloodOnOneCounter(t *testing.T) {
	schema := store(t)
	b := coordpg.New(coordpg.WithConfig(coordpg.Config{DSN: testkit.PackageDSN(t), Schema: schema}))
	if err := b.Start(ctx(t)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	l, _, err := b.Locks().TryAcquire(ctx(t), "lease", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Counters().Add(ctx(t), "k", 1, time.Hour); err != nil {
		t.Fatal(err)
	}
	tx, err := sharedPool(t).Begin(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx(t), `SELECT 1 FROM `+table(schema, "counters")+` FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	const calls = 2000
	totals := make(chan int64, calls)
	callCtx := ctx(t)
	for range calls {
		go func() {
			n, err := b.Counters().Add(callCtx, "k", 1, time.Hour)
			if err != nil {
				t.Error(err)
			}
			totals <- n
		}()
	}
	time.Sleep(300 * time.Millisecond) // for the calls to pile up
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := l.Renew(rctx); err != nil {
		t.Fatalf("Renew during the flood = %v", err)
	}
	if err := tx.Rollback(ctx(t)); err != nil {
		t.Fatal(err)
	}
	seen := map[int64]bool{}
	for range calls {
		seen[<-totals] = true
	}
	for n := int64(2); n <= calls+1; n++ {
		if !seen[n] {
			t.Fatalf("no call was the %dth", n)
		}
	}
}

// A store created again, or put back to an earlier state, closes its
// watchers, also when it has since moved past what they had read.
func TestAWatcherOfAStoreThatWasReplacedIsClosed(t *testing.T) {
	for name, replace := range map[string]func(t *testing.T, schema string){
		"created again": func(t *testing.T, schema string) {
			if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "meta")+` SET epoch = 'another', kv_revision = 5`); err != nil {
				t.Fatal(err)
			}
		},
		"put back": func(t *testing.T, schema string) {
			if _, err := sharedPool(t).Exec(ctx(t), `UPDATE `+table(schema, "kv_history")+` SET at = at + interval '1 second' WHERE revision = 3`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			schema := store(t)
			b := node(t, schema)
			for i := range 3 {
				if _, err := b.KV().Put(ctx(t), fmt.Sprint("k", i), nil); err != nil {
					t.Fatal(err)
				}
			}
			events, err := b.KV().Watch(ctx(t), "")
			if err != nil {
				t.Fatal(err)
			}
			replace(t, schema)
			if _, err := b.KV().Put(ctx(t), "new", nil); err != nil {
				t.Fatal(err)
			}
			select {
			case ev, ok := <-events:
				if ok {
					t.Fatalf("event %+v", ev)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the watch stayed open")
			}
		})
	}
}
