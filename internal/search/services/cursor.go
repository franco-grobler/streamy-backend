package services

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
)

// ErrBadCursor is a cursor this module did not issue.
var ErrBadCursor = errors.New("search: the cursor is not one this module issued")

// EncodeCursor makes the opaque cursor over a hit's sort key and id, shared by
// the HTTP API and the published port.
func EncodeCursor(c *models.Cursor) string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

// DecodeCursor reads a cursor EncodeCursor made. The sort key is checked by
// the query that uses it.
func DecodeCursor(raw string) (*models.Cursor, error) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, ErrBadCursor
	}

	var c models.Cursor
	if err := json.Unmarshal(data, &c); err != nil || c.Key == "" {
		return nil, ErrBadCursor
	}
	if _, err := uuid.Parse(c.ID); err != nil {
		return nil, ErrBadCursor
	}

	return &c, nil
}
