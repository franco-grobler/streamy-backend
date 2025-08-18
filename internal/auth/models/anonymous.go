package models

import (
	"time"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/models"
	uuid "github.com/google/uuid"
)

// AnonymousUser Known user in the system.
type AnonymousUser struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	LastLogin time.Time
	SessionID string
}
