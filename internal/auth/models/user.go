package models

import (
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/pkg/models"
)

// User Known user in the system.
type User struct {
	models.TimeStampedModel
	UUID         uuid.UUID
	Username     string
	PasswordHash string
	LastLogin    time.Time
}

// UserService provides an interface for access and updating data related to
// the User model.
type UserService interface {
	CreateUser(username string, password string) (*User, error)
	GetUserByUsername(username string) (*User, error)
	GetUserByUUID(uuid uuid.UUID) (*User, error)
	UpdateUser(user *User) error
	UpdatePassword(uuid uuid.UUID, raw string) error
	RecordLogin(uuid uuid.UUID) error
	// DeleteUser removes the credential. Deleting one that does not exist is
	// not an error, so a retried deletion converges.
	DeleteUser(uuid uuid.UUID) error
	// ComparePassword reports whether the password matches the user's stored
	// hash. A nil user must still perform a comparison and return false, so
	// that an unknown username cannot be told apart by how long it takes.
	ComparePassword(user *User, password string) bool
}
