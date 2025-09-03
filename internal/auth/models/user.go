package models

import (
	"time"

	uuid "github.com/google/uuid"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/models"
)

// User Known user in the system.
type User struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	Username  string
	Password  string
	LastLogin time.Time
}

// UserService provides an interface for access and updating data related to
// the User model.
type UserService interface {
	CreateUser(username string, password string) (*User, error)
	GetUserByUsername(username string) (*User, error)
	GetUserByUUID(uuid uuid.UUID) (*User, error)
	UpdateUser(user *User) error
	UpdatePassword(raw string) error
}
