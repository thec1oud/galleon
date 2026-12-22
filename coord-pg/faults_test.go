package coordpg_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

// proxy forwards connections to the test database until it is cut: then it
// keeps them open and forwards nothing, as a network that drops packets
// does, while new connections work.
type proxy struct {
	dsn string
	mu  sync.Mutex
	cut chan struct{}
}

func newProxy(t *testing.T) *proxy {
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
	p := &proxy{dsn: u.String(), cut: make(chan struct{})}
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
			cut := p.cut
			p.mu.Unlock()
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

// A listening connection whose other end vanished gives its reader no
// error: the listener finds out by itself, and connects again.
func TestTheListenerNoticesASilentConnection(t *testing.T) {
	schema := store(t)
	p := newProxy(t)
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

// Stop on a database that no longer answers returns when its context ends.
func TestStopHonoursItsContextWhenTheDatabaseIsGone(t *testing.T) {
	p := newProxy(t)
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
