// Package userstest holds what the users module's tests share: a migrated
// database, a fake of the auth port, a reader for the outbox, and an
// authenticator that maps test tokens to callers.
package userstest

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"uuid"

	"github.com/franco-grobler/go-api-gen/runtime/apierr"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	usersmigrations "github.com/franco-grobler/streamy-backend/migrations/users"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/jwt"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

// NewDB returns a fresh database with the users migrations applied, skipping
// t when no test server is configured.
func NewDB(t testing.TB) *pgtest.DB {
	t.Helper()

	db := pgtest.New(t)
	if _, err := migrate.Apply(t.Context(), db.DB, migrate.Module{
		Schema: "users", FS: usersmigrations.FS(),
	}); err != nil {
		t.Fatalf("userstest: migrate: %v", err)
	}

	return db
}

// Auth is a fake auth port. Its zero value creates every credential asked
// for, refuses a username it has already issued, and deletes anything.
type Auth struct {
	mu sync.Mutex

	// CreateErr fails every CreateCredential.
	CreateErr error
	// UserID, when set, is returned by CreateCredential instead of a new
	// UUID.
	UserID string
	// DeleteErrs fail successive DeleteCredential calls, one each, after
	// which they succeed.
	DeleteErrs []error

	// Created maps each username to the credential issued for it.
	Created map[string]string
	// Deleted lists the credentials deleted, in order.
	Deleted []string
}

var _ authcontract.Port = (*Auth)(nil)

// CreateCredential implements authcontract.Port.
func (a *Auth) CreateCredential(
	_ context.Context,
	req *authcontract.CreateCredentialRequest,
) (*authcontract.CreateCredentialResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.CreateErr != nil {
		return nil, a.CreateErr
	}
	if a.Created == nil {
		a.Created = map[string]string{}
	}
	if _, taken := a.Created[req.GetUsername()]; taken {
		return nil, status.Error(codes.AlreadyExists, "the username is taken")
	}

	id := a.UserID
	if id == "" {
		id = uuid.NewV7().String()
	}
	a.Created[req.GetUsername()] = id

	return &authcontract.CreateCredentialResponse{UserId: id}, nil
}

// DeleteCredential implements authcontract.Port.
func (a *Auth) DeleteCredential(
	_ context.Context,
	req *authcontract.DeleteCredentialRequest,
) (*authcontract.DeleteCredentialResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if len(a.DeleteErrs) > 0 {
		err := a.DeleteErrs[0]
		a.DeleteErrs = a.DeleteErrs[1:]
		return nil, err
	}

	a.Deleted = append(a.Deleted, req.GetUserId())
	return &authcontract.DeleteCredentialResponse{}, nil
}

// DeletedIDs returns a copy of Deleted.
func (a *Auth) DeletedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return append([]string(nil), a.Deleted...)
}

// Unavailable is the error a remote auth that cannot be reached returns.
var Unavailable = status.Error(codes.Unavailable, "auth is unavailable")

// Event is one row of users.outbox.
type Event struct {
	Subject string
	Payload []byte
}

// Events returns the events enqueued so far, oldest first.
func Events(t testing.TB, db *pgtest.DB) []Event {
	t.Helper()

	rows, err := db.QueryContext(
		t.Context(),
		`select subject, payload from users.outbox order by id`,
	)
	if err != nil {
		t.Fatalf("userstest: read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()

	var events []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.Subject, &e.Payload); err != nil {
			t.Fatalf("userstest: scan outbox: %v", err)
		}
		events = append(events, e)
	}

	return events
}

// Only returns the payloads of the events on subject, decoded.
func Only[T any, PT interface {
	*T
	proto.Message
}](t testing.TB, events []Event, subject string) []PT {
	t.Helper()

	var out []PT
	for _, e := range events {
		if e.Subject != subject {
			continue
		}
		p := PT(new(T))
		if err := proto.Unmarshal(e.Payload, p); err != nil {
			t.Fatalf("userstest: decode %s: %v", subject, err)
		}
		out = append(out, p)
	}

	return out
}

// Authenticator accepts a token that is a user's UUID, and refuses anything
// else, so a test acts as a user by sending their identifier.
type Authenticator struct{}

// BearerAuth implements the generated Authenticator.
func (Authenticator) BearerAuth(
	ctx context.Context,
	_ *http.Request,
	token string,
) (context.Context, error) {
	id, err := uuid.Parse(token)
	if err != nil {
		return nil, apierr.Unauthorized("invalid token") //nolint:misspell // apierr's name
	}

	return authn.WithCaller(ctx, authn.Caller{UserID: id}), nil
}

// Verifier is the same rule as a pkg/authn Verifier, for building a real
// *authn.Authenticator.
type Verifier struct{}

// VerifyToken implements authn.Verifier.
func (Verifier) VerifyToken(token string) (*jwt.Claims, error) {
	if _, err := uuid.Parse(token); err != nil {
		return nil, errors.New("invalid token")
	}

	claims := &jwt.Claims{Type: jwt.Access}
	claims.Subject = token

	return claims, nil
}
