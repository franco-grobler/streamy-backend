package services

import (
	"context"
	"database/sql"
	"fmt"
	"uuid"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/outbox"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

var _ models.UserService = (*UserService)(nil)

// UserService implements models.UserService.
type UserService struct {
	DB     *sql.DB
	Hasher hashers.Hasher
	// Outbox carries the events a change publishes, in its transaction.
	Outbox *outbox.Outbox

	// dummyHash is compared against when no user was found, so that an unknown
	// username costs the same work as a known one.
	dummyHash string
}

// NewUserService creates a new UserService instance, publishing through ob.
func NewUserService(db *sql.DB, hasher hashers.Hasher, ob *outbox.Outbox) *UserService {
	service := &UserService{DB: db, Hasher: hasher, Outbox: ob}

	// Hashing a value nobody can supply gives a hash with the same parameters,
	// and therefore the same cost, as a real one.
	dummyHash, err := hasher.CreateHash(uuid.New().String())
	if err == nil {
		service.dummyHash = dummyHash
	}

	return service
}

// CreateUser implements models.UserService.
func (u *UserService) CreateUser(username string, password string) (*models.User, error) {
	hashedPassword, err := u.Hasher.CreateHash(password)
	if err != nil {
		return nil, err
	}

	// Both identifiers are generated here rather than by the database, so that
	// the row is fully identified before it is written.
	user := &models.User{
		ID:           uuid.NewV7(),
		UUID:         uuid.NewV7(),
		Username:     username,
		PasswordHash: hashedPassword,
	}

	query := `
		INSERT INTO auth.users (id, uuid, username, password_hash)
		VALUES ($1, $2, $3, $4)
		RETURNING created_at, updated_at, last_login
	`

	err = u.DB.QueryRow(
		query,
		user.ID.String(),
		user.UUID.String(),
		user.Username,
		user.PasswordHash,
	).Scan(&user.CreatedAt, &user.UpdatedAt, &user.LastLogin)
	if err != nil {
		return nil, err
	}

	return user, nil
}

// GetUserByUUID implements models.UserService.
func (u *UserService) GetUserByUUID(uuid uuid.UUID) (*models.User, error) {
	user := &models.User{}

	query := `
		SELECT id, uuid, username, password_hash, created_at, updated_at, last_login
		FROM auth.users
		WHERE uuid = $1 AND deleted_at IS NULL
	`

	err := u.DB.QueryRow(query, uuid.String()).Scan(
		uuidColumn(&user.ID),
		uuidColumn(&user.UUID),
		&user.Username,
		&user.PasswordHash,
		&user.CreatedAt,
		&user.UpdatedAt,
		&user.LastLogin,
	)
	if err != nil {
		return nil, err
	}

	return user, nil
}

// GetUserByUsername implements models.UserService.
func (u *UserService) GetUserByUsername(username string) (*models.User, error) {
	user := &models.User{}

	query := `
		SELECT id, uuid, username, password_hash, created_at, updated_at, last_login
		FROM auth.users
		WHERE username = $1 AND deleted_at IS NULL
	`

	err := u.DB.QueryRow(query, username).Scan(
		uuidColumn(&user.ID),
		uuidColumn(&user.UUID),
		&user.Username,
		&user.PasswordHash,
		&user.CreatedAt,
		&user.UpdatedAt,
		&user.LastLogin,
	)
	if err != nil {
		return nil, err
	}

	return user, nil
}

// UpdateUser implements models.UserService.
func (u *UserService) UpdateUser(user *models.User) error {
	query := `
		UPDATE auth.users
		SET username = $1, updated_at = NOW()
		WHERE uuid = $2
	`

	_, err := u.DB.Exec(query, user.Username, user.UUID.String())
	return err
}

// UpdatePassword implements models.UserService.
func (u *UserService) UpdatePassword(uuid uuid.UUID, raw string) error {
	hashedPassword, err := u.Hasher.CreateHash(raw)
	if err != nil {
		return err
	}

	query := `
		UPDATE auth.users
		SET password_hash = $1, updated_at = NOW()
		WHERE uuid = $2
	`

	_, err = u.DB.Exec(query, hashedPassword, uuid.String())
	return err
}

// DeleteUser implements models.UserService. The row is removed rather than
// marked deleted: account deletion is an erasure, and registration's
// compensation must leave the username free to claim again.
func (u *UserService) DeleteUser(uuid uuid.UUID) error {
	_, err := u.DB.Exec(`DELETE FROM auth.users WHERE uuid = $1`, uuid.String())
	return err
}

// DeleteAccount implements models.UserService. The row stays, disabled, until
// users has erased the profile and removes it through DeleteUser: removing it
// here would leave a profile with no credential, which the monolith's foreign
// key refuses and the micro-services build could not clean up.
func (u *UserService) DeleteAccount(ctx context.Context, id uuid.UUID) error {
	return pg.InTx(ctx, u.DB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE auth.users
			SET deleted_at = NOW(), updated_at = NOW()
			WHERE uuid = $1 AND deleted_at IS NULL`, id.String())
		if err != nil {
			return fmt.Errorf("disable credential: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}

		return u.Outbox.Enqueue(ctx, tx, authcontract.SubjectAccountDeleted,
			&authcontract.AuthAccountDeleted{
				UserId:     id.String(),
				OccurredAt: timestamppb.Now(),
			})
	})
}

// RecordLogin stamps the user's most recent successful authentication.
func (u *UserService) RecordLogin(uuid uuid.UUID) error {
	query := `
		UPDATE auth.users
		SET last_login = NOW()
		WHERE uuid = $1
	`

	_, err := u.DB.Exec(query, uuid.String())
	return err
}

// ComparePassword checks if the provided password matches the stored password hash.
//
// A nil user is compared against a placeholder hash and always fails. Doing the
// work anyway keeps an unknown username indistinguishable from a wrong password
// by response time.
func (u *UserService) ComparePassword(user *models.User, password string) bool {
	if user == nil {
		u.Hasher.CompareHashAndPassword(u.dummyHash, password)
		return false
	}

	return u.Hasher.CompareHashAndPassword(user.PasswordHash, password)
}
