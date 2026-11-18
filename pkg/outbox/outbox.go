// Package outbox makes publishing an event atomic with the state change it
// describes, and makes consuming one idempotent.
//
// A module writes the event into <schema>.outbox inside the transaction that
// changes its state, and the Relay forwards committed rows onto the bus. A
// crash between commit and publish therefore delays the event rather than
// losing it. Delivery is at-least-once, so the consuming side records the
// event_id of everything it has handled in <schema>.processed_events, in the
// same transaction as its own effect, and drops repeats.
//
// Both tables are declared in each module's schema.sql with the DDL in
// Schema, so they belong to the module and migrate with it. The mechanism is
// identical in both builds by design: the monolith could share one
// transaction across modules, and doing so would make its consistency
// behaviour incomparable with the micro-services build.
package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"uuid"

	"google.golang.org/protobuf/proto"

	"github.com/franco-grobler/streamy-backend/pkg/bus"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Schema returns the DDL for a module's outbox and processed-events tables,
// for inclusion in internal/<module>/models/schema.sql.
func Schema(schema string) string {
	return fmt.Sprintf(`-- Events written in the same transaction as the change they describe, and
-- forwarded to the bus by the relay. See pkg/outbox.
create table %[1]s.outbox (
  id uuid primary key,
  subject text not null,
  payload bytea not null,
  header jsonb not null default '{}',
  occurred_at timestamptz not null
);

-- Events this module has already handled, so a redelivery is dropped.
create table %[1]s.processed_events (
  event_id uuid not null,
  consumer text not null,
  processed_at timestamptz not null default now(),
  primary key (event_id, consumer)
);
`, schema)
}

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Outbox writes events for one module's schema.
type Outbox struct {
	schema string
	insert string
	notify string
}

// New returns the outbox for schema. The schema name is interpolated into
// SQL, so it must be a plain lower-case identifier.
func New(schema string) (*Outbox, error) {
	if !identifier.MatchString(schema) {
		return nil, fmt.Errorf("outbox: invalid schema name %q", schema)
	}

	return &Outbox{
		schema: schema,
		insert: `insert into ` + schema + `.outbox (id, subject, payload, header, occurred_at)
			values ($1, $2, $3, $4, $5)`,
		notify: `select pg_notify($1, '')`,
	}, nil
}

// Channel is the Postgres NOTIFY channel the relay for this schema listens
// on.
func (o *Outbox) Channel() string {
	return "streamy_outbox_" + o.schema
}

// Enqueue records an event in tx. It is published only if tx commits.
//
// The NOTIFY is transactional too: Postgres delivers it on commit, so the
// relay wakes as soon as the row is visible rather than on its next poll.
func (o *Outbox) Enqueue(
	ctx context.Context,
	tx *sql.Tx,
	subject string,
	payload proto.Message,
) error {
	msg, err := bus.NewMessage(ctx, subject, payload)
	if err != nil {
		return err
	}

	header, err := json.Marshal(msg.Header)
	if err != nil {
		return fmt.Errorf("outbox: encode header: %w", err)
	}

	if _, err := tx.ExecContext(ctx, o.insert,
		msg.ID.String(), msg.Subject, msg.Data, pg.JSON(header), msg.OccurredAt,
	); err != nil {
		return fmt.Errorf("outbox: enqueue %s: %w", subject, err)
	}

	if _, err := tx.ExecContext(ctx, o.notify, o.Channel()); err != nil {
		return fmt.Errorf("outbox: notify: %w", err)
	}

	return nil
}

// Handler is a consumer's effect, run in the transaction that also records
// the event as processed.
type Handler func(ctx context.Context, tx *sql.Tx, msg bus.Message) error

// Consume wraps h so that each event is applied at most once per consumer,
// however often it is delivered. The consumer name is what distinguishes two
// reactions to one event within a module, e.g. "video.transcode-completed".
func (o *Outbox) Consume(db *sql.DB, consumer string, h Handler) bus.Handler {
	mark := `insert into ` + o.schema + `.processed_events (event_id, consumer)
		values ($1, $2) on conflict do nothing`

	return func(ctx context.Context, msg bus.Message) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("outbox: begin: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		res, err := tx.ExecContext(ctx, mark, msg.ID.String(), consumer)
		if err != nil {
			return fmt.Errorf("outbox: mark processed: %w", err)
		}

		if n, err := res.RowsAffected(); err != nil {
			return fmt.Errorf("outbox: mark processed: %w", err)
		} else if n == 0 {
			// Already applied; acknowledge the redelivery and do nothing.
			return nil
		}

		if err := h(ctx, tx, msg); err != nil {
			return err
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("outbox: commit: %w", err)
		}

		return nil
	}
}

// TypedHandler is a Handler that receives the decoded payload.
type TypedHandler[PT proto.Message] func(ctx context.Context, tx *sql.Tx, msg bus.Message, payload PT) error

// On is Consume for a typed payload. A payload that does not decode is
// dead-lettered immediately rather than retried.
func On[T any, PT interface {
	*T
	proto.Message
}](o *Outbox, db *sql.DB, consumer string, h TypedHandler[PT]) bus.Handler {
	return o.Consume(db, consumer, func(ctx context.Context, tx *sql.Tx, msg bus.Message) error {
		payload, err := bus.Decode[T, PT](msg)
		if err != nil {
			return bus.Permanent(err)
		}

		return h(ctx, tx, msg, payload)
	})
}

// parseID reads an outbox row's identifier.
func parseID(text string) (uuid.UUID, error) {
	id, err := uuid.Parse(text)
	if err != nil {
		return uuid.UUID{}, fmt.Errorf("outbox: row id %q: %w", text, err)
	}

	return id, nil
}
