package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"uuid"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// RelayOptions tunes a relay. Zero values take the defaults.
type RelayOptions struct {
	// DSN, when set, lets the relay LISTEN for the commit-time NOTIFY and
	// forward events immediately. Without it the relay only polls.
	DSN string
	// Poll is the fallback interval between drains. It bounds the delay when
	// a notification is missed, e.g. across a listener reconnect.
	Poll time.Duration
	// Batch is how many rows one drain transaction forwards.
	Batch  int
	Logger *slog.Logger
	// MeterProvider records the relay's metrics: the module's, so they carry
	// its service.name. Nil uses the global provider.
	MeterProvider metric.MeterProvider
}

// Relay forwards committed outbox rows onto the bus.
//
// Rows are claimed with FOR UPDATE SKIP LOCKED, so several replicas of a
// module can run their relays against one table without forwarding a row
// twice in the common case. A crash after publishing but before the delete
// commits does forward it twice, which is the at-least-once the consumers
// already absorb.
type Relay struct {
	outbox *Outbox
	db     *sql.DB
	bus    bus.Bus
	opts   RelayOptions

	claim  string
	delete string

	relayed metric.Int64Counter
	lag     metric.Float64Histogram
}

// Relay returns a relay draining this outbox from db onto b.
func (o *Outbox) Relay(db *sql.DB, b bus.Bus, opts RelayOptions) *Relay {
	if opts.Poll <= 0 {
		opts.Poll = time.Second
	}
	if opts.Batch <= 0 {
		opts.Batch = 256
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}

	if opts.MeterProvider == nil {
		opts.MeterProvider = otel.GetMeterProvider()
	}

	meter := opts.MeterProvider.Meter("github.com/franco-grobler/streamy-backend/pkg/outbox")
	relayed, _ := meter.Int64Counter("streamy.outbox.relayed",
		metric.WithDescription("Outbox rows forwarded to the bus, by schema."))
	lag, _ := meter.Float64Histogram("streamy.outbox.lag",
		metric.WithUnit("s"),
		metric.WithDescription("Time from an event's commit to its forwarding."))

	return &Relay{
		outbox: o,
		db:     db,
		bus:    b,
		opts:   opts,
		claim: `select id, subject, payload, header, occurred_at from ` + o.schema + `.outbox
			order by id limit $1 for update skip locked`,
		delete:  `delete from ` + o.schema + `.outbox where id = any($1::uuid[])`,
		relayed: relayed,
		lag:     lag,
	}
}

// Run drains the outbox until ctx ends.
func (r *Relay) Run(ctx context.Context) error {
	var wake <-chan *pq.Notification

	if r.opts.DSN != "" {
		listener := pq.NewListener(r.opts.DSN, 100*time.Millisecond, 10*time.Second,
			func(_ pq.ListenerEventType, err error) {
				if err != nil {
					r.opts.Logger.Warn("outbox: listener", "schema", r.outbox.schema, "error", err)
				}
			})
		defer func() { _ = listener.Close() }()

		if err := listener.Listen(r.outbox.Channel()); err != nil {
			return fmt.Errorf("outbox: listen: %w", err)
		}
		wake = listener.Notify
	}

	ticker := time.NewTicker(r.opts.Poll)
	defer ticker.Stop()

	for {
		if err := r.Drain(ctx); err != nil && !errors.Is(err, context.Canceled) {
			r.opts.Logger.Error("outbox: drain failed", "schema", r.outbox.schema, "error", err)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-ticker.C:
		}
	}
}

// Drain forwards everything currently committed to the outbox.
func (r *Relay) Drain(ctx context.Context) error {
	for {
		n, err := r.drainBatch(ctx)
		if err != nil {
			return err
		}
		if n < r.opts.Batch {
			return nil
		}
	}
}

func (r *Relay) drainBatch(ctx context.Context) (int, error) {
	var forwarded int

	err := pg.InTx(ctx, r.db, func(tx *sql.Tx) error {
		msgs, err := r.claimRows(ctx, tx)
		if err != nil {
			return err
		}

		ids := r.publish(ctx, msgs)
		if len(ids) == 0 {
			return nil
		}

		if _, err := tx.ExecContext(ctx, r.delete, pg.UUIDs(ids)); err != nil {
			return fmt.Errorf("outbox: delete forwarded rows: %w", err)
		}

		forwarded = len(ids)
		r.relayed.Add(ctx, int64(forwarded),
			metric.WithAttributes(attribute.String("db.namespace", r.outbox.schema)))

		return nil
	})

	return forwarded, err
}

// publish forwards msgs and returns the IDs of those the bus accepted,
// recording each one's lag. A bus
// that can publish a batch gets the whole claim at once; otherwise messages go
// one at a time, stopping at the first the bus refuses. Either way the rows
// not forwarded stay for the next drain.
func (r *Relay) publish(ctx context.Context, msgs []bus.Message) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(msgs))

	if batch, ok := r.bus.(bus.BatchPublisher); ok {
		for i, err := range batch.PublishMessages(ctx, msgs) {
			if err != nil {
				r.opts.Logger.WarnContext(ctx, "outbox: bus refused a message",
					"schema", r.outbox.schema, "subject", msgs[i].Subject, "error", err)
				continue
			}
			ids = append(ids, msgs[i].ID)
			r.recordLag(ctx, msgs[i])
		}

		return ids
	}

	for _, msg := range msgs {
		if err := r.bus.PublishMessage(ctx, msg); err != nil {
			break
		}
		ids = append(ids, msg.ID)
		r.recordLag(ctx, msg)
	}

	return ids
}

func (r *Relay) recordLag(ctx context.Context, msg bus.Message) {
	r.lag.Record(ctx, time.Since(msg.OccurredAt).Seconds(),
		metric.WithAttributes(attribute.String("messaging.destination.name", msg.Subject)))
}

func (r *Relay) claimRows(ctx context.Context, tx *sql.Tx) ([]bus.Message, error) {
	rows, err := tx.QueryContext(ctx, r.claim, r.opts.Batch)
	if err != nil {
		return nil, fmt.Errorf("outbox: claim rows: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []bus.Message
	for rows.Next() {
		var (
			id     string
			msg    bus.Message
			header []byte
		)
		if err := rows.Scan(&id, &msg.Subject, &msg.Data, &header, &msg.OccurredAt); err != nil {
			return nil, fmt.Errorf("outbox: scan row: %w", err)
		}

		if msg.ID, err = parseID(id); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(header, &msg.Header); err != nil {
			return nil, fmt.Errorf("outbox: decode header: %w", err)
		}

		msgs = append(msgs, msg)
	}

	return msgs, rows.Err()
}
