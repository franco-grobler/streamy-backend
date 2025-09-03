package models

import (
	"time"

	uuid "github.com/google/uuid"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/models"
)

// AnonymousUser Known user in the system.
type AnonymousUser struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	LastLogin time.Time
	SessionID string
}

// AnonymousUserService provides an interface for access and updating data related to
// anonymous users.
type AnonymousUserService interface {
	Create() (*AnonymousUser, error)
	GetByUUID(uuid string) (*AnonymousUser, error)
	GetBySessionID(sessionID string) (*AnonymousUser, error)
	DeleteByUUID(uuid string) error
	DeleteBySessionId(sessionID string) error
}
