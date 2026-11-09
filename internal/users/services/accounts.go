package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"uuid"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	grpccodes "google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/users"
	"github.com/franco-grobler/streamy-backend/internal/users/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

var _ models.Accounts = (*Accounts)(nil)

// The outcomes streamy.users.registrations is recorded with.
const (
	OutcomeCreated            = "created"
	OutcomeReconnected        = "reconnected"
	OutcomeReconnectRefused   = "reconnect_refused"
	OutcomeUsernameTaken      = "username_taken"
	OutcomeCredentialFailed   = "credential_failed"
	OutcomeCompensated        = "compensated"
	OutcomeCompensationFailed = "compensation_failed"
)

// The reasons a credential is queued for cleanup.
const (
	cleanupRegistration = "registration"
	cleanupDeletion     = "deletion"
)

// maxCleanupBackoff caps how long a failing cleanup waits between attempts.
const maxCleanupBackoff = time.Hour

// ImageDeleter removes branding images once the channel that held them is
// gone.
type ImageDeleter interface {
	Delete(ctx context.Context, key string) error
}

// AccountsOptions tunes Accounts. Zero values take the defaults.
type AccountsOptions struct {
	// OrphanGrace is how long a credential left behind by a failed
	// compensation waits for its owner to reconnect before it is deleted.
	OrphanGrace time.Duration
	// CleanupInterval is the base of the backoff between cleanup attempts.
	CleanupInterval time.Duration
}

// Accounts implements models.Accounts: registration and reconnection, which
// span users and auth, and the erasure of an account whose holder deleted it
// in auth (AccountDeleted).
type Accounts struct {
	db      *sql.DB
	outbox  *outbox.Outbox
	auth    authcontract.Port
	images  ImageDeleter
	options AccountsOptions
}

// NewAccounts returns Accounts calling auth through port.
func NewAccounts(
	db *sql.DB,
	ob *outbox.Outbox,
	auth authcontract.Port,
	images ImageDeleter,
	options AccountsOptions,
) *Accounts {
	if options.OrphanGrace <= 0 {
		options.OrphanGrace = 24 * time.Hour
	}
	if options.CleanupInterval <= 0 {
		options.CleanupInterval = time.Minute
	}

	return &Accounts{db: db, outbox: ob, auth: auth, images: images, options: options}
}

// Register implements models.Accounts. It is the saga in
// docs/design/users.md: the credential first, then the profile and its
// profile.created in one local transaction, and a failed profile write
// compensated by deleting the credential again.
func (a *Accounts) Register(ctx context.Context, reg models.Registration) (*models.Profile, error) {
	res, err := a.createCredential(ctx, reg.Username, reg.Password)
	if err != nil {
		if status.Code(err) == grpccodes.AlreadyExists {
			countRegistration(ctx, OutcomeUsernameTaken)
			return nil, models.ErrUsernameTaken
		}

		countRegistration(ctx, OutcomeCredentialFailed)
		return nil, fmt.Errorf("%w: %w", models.ErrCredentialUnavailable, err)
	}

	id, err := uuid.Parse(res.GetUserId())
	if err != nil {
		// Nothing can be compensated without the identifier, and a provider
		// that returns a malformed one has not created a usable credential.
		countRegistration(ctx, OutcomeCredentialFailed)
		return nil, fmt.Errorf(
			"%w: auth returned user_id %q",
			models.ErrCredentialUnavailable,
			res.GetUserId(),
		)
	}

	profile, err := a.insertProfile(ctx, id, reg.NewProfile, false)
	if err == nil {
		countRegistration(ctx, OutcomeCreated)
		return profile, nil
	}

	return nil, a.compensate(ctx, id, err)
}

// compensate deletes the credential a failed registration created. When that
// fails too the credential is queued for the sweep, after a grace period in
// which its owner can still sign in and reconnect to it.
func (a *Accounts) compensate(ctx context.Context, id uuid.UUID, cause error) error {
	// The caller may have gone, but the credential is still there: the
	// compensation must not be cancelled with the request.
	ctx = context.WithoutCancel(ctx)

	users.Logger.WarnContext(ctx, "registration: profile write failed; compensating",
		"user_id", id.String(), "error", cause)

	deleteErr := a.deleteCredential(ctx, id)
	if deleteErr == nil {
		countCompensation(ctx, cleanupRegistration, true)
		countRegistration(ctx, OutcomeCompensated)
		return fmt.Errorf("%w: %w", models.ErrRegistrationCompensated, cause)
	}

	countCompensation(ctx, cleanupRegistration, false)
	countRegistration(ctx, OutcomeCompensationFailed)

	if err := a.queueCleanup(ctx, a.db, id, cleanupRegistration,
		time.Now().Add(a.options.OrphanGrace), deleteErr); err != nil {
		// The database that refused the profile may refuse this too. The
		// credential is then only recoverable by its owner reconnecting.
		users.Logger.ErrorContext(ctx, "registration: could not queue the orphaned credential",
			"user_id", id.String(), "error", err)
	} else {
		users.Logger.ErrorContext(
			ctx,
			"registration: compensation failed; credential queued for cleanup",
			"user_id",
			id.String(),
			"error",
			deleteErr,
		)
	}

	return fmt.Errorf("%w: %w", models.ErrRegistrationIncomplete, errors.Join(cause, deleteErr))
}

// Reconnect implements models.Accounts. The caller has signed in to auth
// with the credential, which is the proof of ownership users cannot check
// itself, so the profile is created for the credential's identifier.
func (a *Accounts) Reconnect(
	ctx context.Context,
	userID uuid.UUID,
	p models.NewProfile,
) (*models.Profile, error) {
	profile, err := a.insertProfile(ctx, userID, p, true)
	switch {
	case err == nil:
		countRegistration(ctx, OutcomeReconnected)
	case errors.Is(err, models.ErrProfileExists), errors.Is(err, models.ErrAccountErased):
		countRegistration(ctx, OutcomeReconnectRefused)
	}

	return profile, err
}

// insertProfile writes a profile and its profile.created. A reconnection
// also checks the account was not deleted, and drops the queued cleanup of
// its credential, under the lock the sweep and deletion take.
func (a *Accounts) insertProfile(
	ctx context.Context,
	id uuid.UUID,
	p models.NewProfile,
	reconnect bool,
) (*models.Profile, error) {
	var profile *models.Profile

	err := pg.InTx(ctx, a.db, func(tx *sql.Tx) error {
		if reconnect {
			if err := lockAccount(ctx, tx, id); err != nil {
				return err
			}

			erased, err := exists(
				ctx,
				tx,
				`select 1 from users.erased_accounts where auth_id = $1`,
				id,
			)
			if err != nil {
				return err
			}
			if erased {
				return models.ErrAccountErased
			}

			if _, err := tx.ExecContext(
				ctx,
				`delete from users.credential_cleanups where auth_id = $1`,
				id.String(),
			); err != nil {
				return fmt.Errorf("drop cleanup: %w", err)
			}
		}

		_, err := tx.ExecContext(ctx, `
			insert into users.profiles (auth_id, display_name, country) values ($1, $2, $3)`,
			id.String(), p.DisplayName, p.Country)
		if pg.IsUniqueViolation(err) {
			return models.ErrProfileExists
		}
		if err != nil {
			return fmt.Errorf("insert profile: %w", err)
		}

		country := ""
		if p.Country != nil {
			country = *p.Country
		}
		if err := a.outbox.Enqueue(
			ctx,
			tx,
			userscontract.SubjectProfileCreated,
			&userscontract.UsersProfileCreated{
				UserId:     id.String(),
				Country:    country,
				OccurredAt: timestamppb.Now(),
			},
		); err != nil {
			return err
		}

		profile, err = getProfile(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}

	return profile, nil
}

// ConsumerAccountDeleted names users' reaction to streamy.auth.account.deleted
// in processed_events.
const ConsumerAccountDeleted = "users.account-deleted"

// AccountDeleted handles streamy.auth.account.deleted: the account holder
// deleted their account in auth, with their password, and auth has disabled
// the credential so it can no longer sign in.
//
// The profile goes first, in the transaction that records the event as
// processed, so a redelivery does nothing and a failure leaves the event to
// be redelivered whole. That transaction also queues the credential for the
// sweep, so a crash before the next step still converges. Then the credential
// is removed through auth, which is the one call this makes to another
// module, and the branding images from storage: rows before objects, so the
// store may hold orphans but never the reverse.
func (a *Accounts) AccountDeleted() bus.Handler {
	return func(ctx context.Context, msg bus.Message) error {
		var (
			userID uuid.UUID
			images []string
			erased bool
		)

		apply := outbox.On(a.outbox, a.db, ConsumerAccountDeleted,
			func(
				ctx context.Context,
				tx *sql.Tx,
				_ bus.Message,
				e *authcontract.AuthAccountDeleted,
			) error {
				id, err := uuid.Parse(e.GetUserId())
				if err != nil {
					return bus.Permanent(fmt.Errorf("account deleted: user_id %q: %w",
						e.GetUserId(), err))
				}

				userID = id
				images, err = a.erase(ctx, tx, id)
				erased = err == nil
				return err
			})
		if err := apply(ctx, msg); err != nil {
			return err
		}

		if erased {
			a.finishDeletion(ctx, userID, images)
		}

		return nil
	}
}

// erase is the transactional half of an account deletion: the profile, its
// channels and preferences, the erasure record that stops the credential
// reconnecting, the credential's place in the cleanup queue, and
// profile.deleted. It returns the branding images to remove once it commits.
// Erasing an account whose profile is already gone still records the erasure
// and publishes, so every module cascades on rows a credential without a
// profile may have written.
func (a *Accounts) erase(ctx context.Context, tx *sql.Tx, userID uuid.UUID) ([]string, error) {
	if err := lockAccount(ctx, tx, userID); err != nil {
		return nil, err
	}

	channelIDs, images, err := ownedChannels(ctx, tx, userID)
	if err != nil {
		return nil, err
	}

	if err := eraseAccount(ctx, tx, userID); err != nil {
		return nil, err
	}

	if len(channelIDs) > 0 {
		// Handles are retained, not deleted, so a channel with an audience
		// cannot have its handle taken the moment it is freed.
		if _, err := tx.ExecContext(ctx, `
			update users.handles set channel_id = null, released_at = now()
			where channel_id = any($1::uuid[])`, pg.UUIDs(channelIDs)); err != nil {
			return nil, fmt.Errorf("release handles: %w", err)
		}
	}

	// Channels, their links and the preferences cascade.
	if _, err := tx.ExecContext(ctx,
		`delete from users.profiles where auth_id = $1`, userID.String()); err != nil {
		return nil, fmt.Errorf("delete profile: %w", err)
	}

	// Queued now and dropped once auth confirms, so that a crash between
	// this commit and the call still leaves the sweep to remove the
	// credential.
	if err := a.queueCleanup(ctx, tx, userID, cleanupDeletion,
		time.Now().Add(a.options.CleanupInterval), nil); err != nil {
		return nil, err
	}

	ids := make([]string, len(channelIDs))
	for i, c := range channelIDs {
		ids[i] = c.String()
	}

	return images, a.outbox.Enqueue(
		ctx,
		tx,
		userscontract.SubjectProfileDeleted,
		&userscontract.UsersProfileDeleted{
			UserId:     userID.String(),
			ChannelIds: ids,
			OccurredAt: timestamppb.Now(),
		},
	)
}

// finishDeletion runs what follows a committed erasure: removing the
// credential, which auth only disabled, and the branding images. Neither can
// fail the deletion; the sweep retries the credential.
func (a *Accounts) finishDeletion(ctx context.Context, userID uuid.UUID, images []string) {
	// The erasure is committed; what follows must finish even if the
	// delivery is abandoned.
	ctx = context.WithoutCancel(ctx)

	if err := a.deleteCredential(ctx, userID); err != nil {
		users.Logger.WarnContext(ctx, "account deletion: credential not deleted; swept later",
			"user_id", userID.String(), "error", err)
	} else if _, err := a.db.ExecContext(ctx,
		`delete from users.credential_cleanups where auth_id = $1`, userID.String(),
	); err != nil {
		// The sweep finds the credential gone, which DeleteCredential
		// accepts, and drops the row then.
		users.Logger.WarnContext(ctx, "account deletion: cleanup row not dropped",
			"user_id", userID.String(), "error", err)
	}

	// Rows before objects: the store may hold orphans, never the reverse.
	for _, key := range images {
		if err := a.images.Delete(ctx, key); err != nil {
			users.Logger.WarnContext(ctx, "account deletion: branding image not deleted",
				"key", key, "error", err)
		}
	}
}

// ownedChannels lists the channels a user owns and their branding images.
func ownedChannels(
	ctx context.Context,
	tx *sql.Tx,
	userID uuid.UUID,
) ([]uuid.UUID, []string, error) {
	rows, err := tx.QueryContext(ctx,
		`select id, avatar_key, banner_key from users.channels where owner_id = $1 for update`,
		userID.String())
	if err != nil {
		return nil, nil, fmt.Errorf("list channels: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		ids    []uuid.UUID
		images []string
	)
	for rows.Next() {
		var (
			id             uuid.UUID
			avatar, banner sql.NullString
		)
		if err := rows.Scan(pg.UUID(&id), &avatar, &banner); err != nil {
			return nil, nil, fmt.Errorf("scan channel: %w", err)
		}

		ids = append(ids, id)
		for _, key := range []sql.NullString{avatar, banner} {
			if key.Valid {
				images = append(images, key.String)
			}
		}
	}

	return ids, images, rows.Err()
}

// Sweep retries the credential cleanups that are due, and returns how many
// it completed. A registration orphan whose owner reconnected in the
// meantime is dropped rather than deleted.
func (a *Accounts) Sweep(ctx context.Context, batch int) (int, error) {
	if batch <= 0 {
		batch = 100
	}

	due, err := a.dueCleanups(ctx, batch)
	if err != nil {
		return 0, err
	}

	done := 0
	for _, c := range due {
		finished, err := a.cleanup(ctx, c)
		if err != nil {
			return done, err
		}
		if finished {
			done++
		}
	}

	return done, nil
}

type cleanup struct {
	id       uuid.UUID
	reason   string
	attempts int
}

func (a *Accounts) dueCleanups(ctx context.Context, batch int) ([]cleanup, error) {
	rows, err := a.db.QueryContext(ctx, `
		select auth_id, reason, attempts from users.credential_cleanups
		where not_before <= now() order by not_before limit $1`, batch)
	if err != nil {
		return nil, fmt.Errorf("list cleanups: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var due []cleanup
	for rows.Next() {
		var c cleanup
		if err := rows.Scan(pg.UUID(&c.id), &c.reason, &c.attempts); err != nil {
			return nil, fmt.Errorf("scan cleanup: %w", err)
		}
		due = append(due, c)
	}

	return due, rows.Err()
}

// cleanup deletes one queued credential. It reports whether the row is
// finished with; an error is the database failing, which ends the sweep.
func (a *Accounts) cleanup(ctx context.Context, c cleanup) (bool, error) {
	if c.reason == cleanupRegistration {
		reconnected := false

		// Settle the race with a reconnection under the account lock: either
		// the profile is already there and the credential is kept, or the
		// account is erased first, so a reconnection after this point is
		// refused instead of creating a profile for a deleted credential.
		err := pg.InTx(ctx, a.db, func(tx *sql.Tx) error {
			if err := lockAccount(ctx, tx, c.id); err != nil {
				return err
			}

			var err error
			reconnected, err = exists(
				ctx,
				tx,
				`select 1 from users.profiles where auth_id = $1`,
				c.id,
			)
			if err != nil {
				return err
			}
			if reconnected {
				_, err = tx.ExecContext(ctx,
					`delete from users.credential_cleanups where auth_id = $1`, c.id.String())
				return err
			}

			return eraseAccount(ctx, tx, c.id)
		})
		if err != nil {
			return false, fmt.Errorf("cleanup %s: %w", c.id, err)
		}
		if reconnected {
			return true, nil
		}
	}

	if err := a.deleteCredential(ctx, c.id); err != nil {
		countCompensation(ctx, "sweep", false)

		backoff := a.options.CleanupInterval << min(c.attempts, 16)
		if backoff > maxCleanupBackoff || backoff <= 0 {
			backoff = maxCleanupBackoff
		}

		_, uerr := a.db.ExecContext(ctx, `
			update users.credential_cleanups
			set attempts = attempts + 1, last_error = $2, not_before = $3
			where auth_id = $1`, c.id.String(), err.Error(), time.Now().Add(backoff))
		if uerr != nil {
			return false, fmt.Errorf("record cleanup failure: %w", uerr)
		}

		return false, nil
	}

	countCompensation(ctx, "sweep", true)

	if _, err := a.db.ExecContext(ctx,
		`delete from users.credential_cleanups where auth_id = $1`, c.id.String()); err != nil {
		return false, fmt.Errorf("drop cleanup: %w", err)
	}

	return true, nil
}

// queueCleanup queues a credential for the sweep. cause is why auth has not
// deleted it yet, or nil when no attempt has been made.
func (a *Accounts) queueCleanup(
	ctx context.Context,
	q pg.Querier,
	id uuid.UUID,
	reason string,
	notBefore time.Time,
	cause error,
) error {
	var lastError sql.NullString
	if cause != nil {
		lastError = sql.NullString{String: cause.Error(), Valid: true}
	}

	_, err := q.ExecContext(ctx, `
		insert into users.credential_cleanups (auth_id, reason, not_before, last_error)
		values ($1, $2, $3, $4)
		on conflict (auth_id) do update set
			reason = excluded.reason, not_before = excluded.not_before, last_error = excluded.last_error`,
		id.String(), reason, notBefore, lastError)
	if err != nil {
		return fmt.Errorf("queue cleanup: %w", err)
	}

	return nil
}

// createCredential is the cross-module hop, in a span of its own so it is a
// visible segment of the trace in both builds.
func (a *Accounts) createCredential(
	ctx context.Context,
	username, password string,
) (*authcontract.CreateCredentialResponse, error) {
	ctx, span := users.Tracer.Start(
		ctx,
		"auth.CreateCredential",
		trace.WithSpanKind(trace.SpanKindClient),
	)
	defer span.End()

	res, err := a.auth.CreateCredential(ctx, &authcontract.CreateCredentialRequest{
		Username: username,
		Password: password,
	})
	recordPortError(span, err)

	return res, err
}

func (a *Accounts) deleteCredential(ctx context.Context, id uuid.UUID) error {
	ctx, span := users.Tracer.Start(
		ctx,
		"auth.DeleteCredential",
		trace.WithSpanKind(trace.SpanKindClient),
	)
	defer span.End()

	_, err := a.auth.DeleteCredential(
		ctx,
		&authcontract.DeleteCredentialRequest{UserId: id.String()},
	)
	recordPortError(span, err)

	return err
}

func recordPortError(span trace.Span, err error) {
	if err == nil {
		return
	}

	span.SetAttributes(attribute.String("rpc.grpc.status_code", status.Code(err).String()))
	span.SetStatus(codes.Error, status.Code(err).String())
}

// lockAccount serialises the writers that decide whether an account has a
// profile: reconnection, deletion and the sweep.
func lockAccount(ctx context.Context, tx *sql.Tx, id uuid.UUID) error {
	if _, err := tx.ExecContext(ctx,
		`select pg_advisory_xact_lock(hashtextextended('streamy.users:' || $1, 0))`, id.String(),
	); err != nil {
		return fmt.Errorf("lock account: %w", err)
	}

	return nil
}

func eraseAccount(ctx context.Context, tx *sql.Tx, id uuid.UUID) error {
	if _, err := tx.ExecContext(
		ctx,
		`insert into users.erased_accounts (auth_id) values ($1) on conflict do nothing`,
		id.String(),
	); err != nil {
		return fmt.Errorf("record erasure: %w", err)
	}

	return nil
}

func exists(ctx context.Context, tx *sql.Tx, query string, id uuid.UUID) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, query, id.String()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check: %w", err)
	}

	return true, nil
}

func countRegistration(ctx context.Context, outcome string) {
	users.Registrations.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func countCompensation(ctx context.Context, trigger string, ok bool) {
	outcome := "failed"
	if ok {
		outcome = "succeeded"
	}

	users.Compensations.Add(ctx, 1, metric.WithAttributes(
		attribute.String("outcome", outcome),
		attribute.String("trigger", trigger),
	))
}
