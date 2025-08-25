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
