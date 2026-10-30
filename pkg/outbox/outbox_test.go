package outbox_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
