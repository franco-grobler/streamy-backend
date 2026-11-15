package outbox_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func setup(t *testing.T) (*pgtest.DB, *outbox.Outbox) {
	t.Helper()

	db := pgtest.New(t)
	db.MustExec(t, "create schema demo;\n"+outbox.Schema("demo")+
		"create table demo.things (id int primary key);")

	ob, err := outbox.New("demo")
	require.NoError(t, err)

	return db, ob
}

func outboxRows(t *testing.T, db *sql.DB) int {
	t.Helper()

	var n int
	require.NoError(t, db.QueryRow("select count(*) from demo.outbox").Scan(&n))

	return n
}

func TestNewRejectsUnsafeSchemaNames(t *testing.T) {
	for _, name := range []string{"", "Demo", "demo;drop", "1demo", "de mo"} {
		_, err := outbox.New(name)
		assert.Error(t, err, name)
	}
}

func TestEnqueueIsTransactional(t *testing.T) {
	db, ob := setup(t)

	rollback := errors.New("rollback")
	err := pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		if _, err := tx.Exec("insert into demo.things values (1)"); err != nil {
			return err
		}
		require.NoError(
			t,
			ob.Enqueue(t.Context(), tx, "streamy.demo.created", wrapperspb.String("1")),
		)
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	assert.Zero(t, outboxRows(t, db.DB), "a rolled back change publishes nothing")

	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		return ob.Enqueue(t.Context(), tx, "streamy.demo.created", wrapperspb.String("2"))
	}))
	assert.Equal(t, 1, outboxRows(t, db.DB))
}

func TestRelayForwardsAndDeletes(t *testing.T) {
	db, ob := setup(t)
	b := bus.NewMemory(bus.MemoryOptions{})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	var mu sync.Mutex
	var got []string
	require.NoError(t, b.Subscribe("streamy.demo.created", "test", bus.On(
		func(_ context.Context, _ bus.Message, p *wrapperspb.StringValue) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, p.GetValue())
			return nil
		})))

	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		for _, v := range []string{"a", "b", "c"} {
			if err := ob.Enqueue(
				t.Context(),
				tx,
				"streamy.demo.created",
				wrapperspb.String(v),
			); err != nil {
				return err
			}
		}
		return nil
	}))

	relay := ob.Relay(db.DB, b, outbox.RelayOptions{Batch: 2})
	require.NoError(t, relay.Drain(t.Context()))

	assert.Zero(t, outboxRows(t, db.DB))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == 3
	}, 2*time.Second, time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.ElementsMatch(t, []string{"a", "b", "c"}, got)
}

func TestRelayWakesOnNotify(t *testing.T) {
	db, ob := setup(t)
	b := bus.NewMemory(bus.MemoryOptions{})
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	delivered := make(chan time.Time, 1)
	require.NoError(t, b.Subscribe("streamy.demo.created", "test",
		func(context.Context, bus.Message) error {
			delivered <- time.Now()
			return nil
		}))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// A poll far longer than the test proves the NOTIFY did the waking.
	relay := ob.Relay(db.DB, b, outbox.RelayOptions{DSN: db.DSN, Poll: time.Hour})
	done := make(chan error, 1)
	go func() { done <- relay.Run(ctx) }()

	// Let the listener subscribe before committing.
	time.Sleep(200 * time.Millisecond)

	committed := time.Now()
	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		return ob.Enqueue(t.Context(), tx, "streamy.demo.created", wrapperspb.String("x"))
	}))

	select {
	case at := <-delivered:
		assert.Less(t, at.Sub(committed), 2*time.Second)
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not wake on notify")
	}

	cancel()
	assert.NoError(t, <-done)
}

func TestRelayKeepsRowsTheBusRefused(t *testing.T) {
	db, ob := setup(t)
	b := bus.NewMemory(bus.MemoryOptions{})
	require.NoError(t, b.Close(t.Context()))

	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		return ob.Enqueue(t.Context(), tx, "streamy.demo.created", wrapperspb.String("x"))
	}))

	require.NoError(t, ob.Relay(db.DB, b, outbox.RelayOptions{}).Drain(t.Context()))
	assert.Equal(t, 1, outboxRows(t, db.DB), "an unpublished row stays for the next drain")
}

func TestConsumeAppliesEachEventOnce(t *testing.T) {
	db, ob := setup(t)

	var applied atomic.Int32
	handler := outbox.On(ob, db.DB, "demo.counter",
		func(ctx context.Context, tx *sql.Tx, _ bus.Message, p *wrapperspb.StringValue) error {
			applied.Add(1)
			_, err := tx.ExecContext(ctx, "insert into demo.things values ($1)", len(p.GetValue()))
			return err
		})

	msg, err := bus.NewMessage(t.Context(), "streamy.demo.created", wrapperspb.String("abc"))
	require.NoError(t, err)

	require.NoError(t, handler(t.Context(), msg))
	require.NoError(t, handler(t.Context(), msg), "a redelivery is acknowledged")
	assert.Equal(t, int32(1), applied.Load())

	// A different consumer in the same module still sees the event.
	other := ob.Consume(db.DB, "demo.other", func(context.Context, *sql.Tx, bus.Message) error {
		applied.Add(1)
		return nil
	})
	require.NoError(t, other(t.Context(), msg))
	assert.Equal(t, int32(2), applied.Load())
}

func TestConsumeRollsBackOnHandlerError(t *testing.T) {
	db, ob := setup(t)

	fail := true
	handler := ob.Consume(
		db.DB,
		"demo.flaky",
		func(ctx context.Context, tx *sql.Tx, _ bus.Message) error {
			if _, err := tx.ExecContext(ctx, "insert into demo.things values (7)"); err != nil {
				return err
			}
			if fail {
				return errors.New("transient")
			}
			return nil
		},
	)

	msg, err := bus.NewMessage(t.Context(), "s", wrapperspb.String("x"))
	require.NoError(t, err)

	require.Error(t, handler(t.Context(), msg))
	fail = false
	require.NoError(t, handler(t.Context(), msg), "a failed attempt is not recorded as processed")

	var n int
	require.NoError(t, db.QueryRow("select count(*) from demo.things").Scan(&n))
	assert.Equal(t, 1, n)
}

func TestOnDeadLettersUndecodablePayloads(t *testing.T) {
	db, ob := setup(t)

	handler := outbox.On(ob, db.DB, "demo.typed",
		func(context.Context, *sql.Tx, bus.Message, *wrapperspb.StringValue) error { return nil })

	msg, err := bus.NewMessage(t.Context(), "s", wrapperspb.String("x"))
	require.NoError(t, err)
	msg.Data = []byte{0xff, 0xff}

	err = handler(t.Context(), msg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "decode")
}

// batchBus publishes whole batches, as a broker client that pipelines its
// acknowledgements does, and refuses the second message of each.
type batchBus struct {
	bus.Bus

	mu      sync.Mutex
	batches [][]bus.Message
}

func (b *batchBus) PublishMessage(context.Context, bus.Message) error {
	return errors.New("the relay must publish through PublishMessages")
}

func (b *batchBus) PublishMessages(_ context.Context, msgs []bus.Message) []error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.batches = append(b.batches, msgs)

	errs := make([]error, len(msgs))
	if len(msgs) > 1 {
		errs[1] = errors.New("refused")
	}

	return errs
}

// A bus that can publish a batch is given the whole claim at once, and only
// the rows it accepted are deleted.
func TestRelayPublishesABatchWhenTheBusCan(t *testing.T) {
	db, ob := setup(t)
	b := &batchBus{}

	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		for _, v := range []string{"a", "b", "c"} {
			if err := ob.Enqueue(
				t.Context(),
				tx,
				"streamy.demo.created",
				wrapperspb.String(v),
			); err != nil {
				return err
			}
		}
		return nil
	}))

	require.NoError(t, ob.Relay(db.DB, b, outbox.RelayOptions{Batch: 10}).Drain(t.Context()))

	b.mu.Lock()
	defer b.mu.Unlock()
	require.Len(t, b.batches, 1)
	require.Len(t, b.batches[0], 3)
	refused := b.batches[0][1].ID

	var left string
	require.NoError(t, db.QueryRow("select id from demo.outbox").Scan(&left))
	assert.Equal(t, refused.String(), left)
	assert.Equal(t, 1, outboxRows(t, db.DB))
}

// The whole path the micro-services build uses: rows written in a
// transaction, relayed in batches to JetStream, consumed once each.
func TestRelayForwardsEveryRowThroughJetStream(t *testing.T) {
	db, ob := setup(t)
	srv, err := server.NewServer(&server.Options{
		Host: "127.0.0.1", Port: server.RANDOM_PORT, JetStream: true,
		StoreDir: t.TempDir(), NoLog: true, NoSigs: true,
	})
	require.NoError(t, err)
	go srv.Start()
	require.True(t, srv.ReadyForConnections(10*time.Second))
	t.Cleanup(srv.Shutdown)

	b, err := bus.NewNATS(t.Context(), bus.NATSOptions{URL: srv.ClientURL()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	var mu sync.Mutex
	seen := map[string]int{}
	require.NoError(t, b.Subscribe("streamy.demo.created", "test", bus.On(
		func(_ context.Context, _ bus.Message, p *wrapperspb.StringValue) error {
			mu.Lock()
			defer mu.Unlock()
			seen[p.GetValue()]++
			return nil
		})))

	const n = 300
	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		for i := range n {
			if err := ob.Enqueue(t.Context(), tx, "streamy.demo.created",
				wrapperspb.String(fmt.Sprint(i))); err != nil {
				return err
			}
		}
		return nil
	}))

	require.NoError(t, ob.Relay(db.DB, b, outbox.RelayOptions{Batch: 256}).Drain(t.Context()))

	assert.Zero(t, outboxRows(t, db.DB))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == n
	}, 10*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for v, times := range seen {
		assert.Equal(t, 1, times, "row %s", v)
	}
}
