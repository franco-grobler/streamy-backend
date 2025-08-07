package models

import (
	"streamy/pkg/models"
	"time"

	uuid "github.com/google/uuid"
)

// AnonomousUser Known user in the system.
type AnonomousUser struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	LastLogin time.Time
	SessionID string
}
