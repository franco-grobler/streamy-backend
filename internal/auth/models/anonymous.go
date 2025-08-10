package models

import (
	"streamy/pkg/models"
	"time"

	uuid "github.com/google/uuid"
)

// AnonymousUser Known user in the system.
type AnonymousUser struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	LastLogin time.Time
	SessionID string
}
