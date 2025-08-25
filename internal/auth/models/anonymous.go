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
