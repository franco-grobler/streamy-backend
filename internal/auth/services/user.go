package services

import (
	"database/sql"

	"github.com/google/uuid"

	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/hashers"
	"github.com/Franco-from-Owlish/streamy-backend/internal/auth/models"
)

var _ models.UserService = (*UserService)(nil)

// UserService implements models.UserService.
type UserService struct {
	DB     *sql.DB
	Hasher hashers.Hasher
}

// NewUserService creates a new UserService instance.
func NewUserService(db *sql.DB, hasher hashers.Hasher) *UserService {
	return &UserService{DB: db, Hasher: hasher}
}

// CreateUser implements models.UserService.
func (u *UserService) CreateUser(username string, password string) (*models.User, error) {
	hashedPassword, err := u.Hasher.CreateHash(password)
	if err != nil {
		return nil, err
	}

	user := &models.User{
		UUID:         uuid.New(),
		Username:     username,
		PasswordHash: hashedPassword,
	}

	query := `
		INSERT INTO users (uuid, username, password_hash)
		VALUES ($1, $2, $3)
		RETURNING created_at, updated_at, last_login
	`

	err = u.DB.QueryRow(
		query,
		user.UUID,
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
		SELECT uuid, username, password_hash, created_at, updated_at, last_login
		FROM users
		WHERE uuid = $1
	`

	err := u.DB.QueryRow(query, uuid).Scan(
		&user.UUID,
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
		SELECT uuid, username, password_hash, created_at, updated_at, last_login
		FROM users
		WHERE username = $1
	`

	err := u.DB.QueryRow(query, username).Scan(
		&user.UUID,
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
		UPDATE users
		SET username = $1, updated_at = NOW()
		WHERE uuid = $2
	`

	_, err := u.DB.Exec(query, user.Username, user.UUID)
	return err
}

// UpdatePassword implements models.UserService.
func (u *UserService) UpdatePassword(uuid uuid.UUID, raw string) error {
	hashedPassword, err := u.Hasher.CreateHash(raw)
	if err != nil {
		return err
	}

	query := `
		UPDATE users
		SET password_hash = $1, updated_at = NOW()
		WHERE uuid = $2
	`

	_, err = u.DB.Exec(query, hashedPassword, uuid)
	return err
}

// ComparePassword checks if the provided password matches the stored password hash.
func (u *UserService) ComparePassword(user *models.User, password string) bool {
	return u.Hasher.CompareHashAndPassword(user.PasswordHash, password)
}
