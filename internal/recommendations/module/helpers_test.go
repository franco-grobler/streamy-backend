package module

import "github.com/franco-grobler/streamy-backend/internal/recommendations/models"

func errNotFound() error { return models.ErrNotFound }
