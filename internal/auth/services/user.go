package services

import (
	"database/sql"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/auth/hashers"
	"github.com/franco-grobler/streamy-backend/internal/auth/models"
)

var _ models.UserService = (*UserService)(nil)

// UserService implements models.UserService.
type UserService struct {
	DB     *sql.DB
	Hasher hashers.Hasher

	// dummyHash is compared against when no user was found, so that an unknown
	// username costs the same work as a known one.
	dummyHash string
}

// NewUserService creates a new UserService instance.
func NewUserService(db *sql.DB, hasher hashers.Hasher) *UserService {
	service := &UserService{DB: db, Hasher: hasher}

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
		WHERE uuid = $1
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
		WHERE username = $1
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
