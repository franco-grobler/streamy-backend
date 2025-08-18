package models

import (
	"time"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/models"
	uuid "github.com/google/uuid"
)

// User Known user in the system.
type User struct {
	models.TimeStampedModel
	UUID      uuid.UUID
	Username  string
	Password  string
	LastLogin time.Time
}
