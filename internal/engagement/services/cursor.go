package services

import (
	"encoding/base64"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/engagement/models"
)

// Cursors are opaque base64url over the sort key and the row's UUID, never an
// offset, so a page stays correct while rows are added in front of it.

// timeCursor encodes a position in a list sorted by a timestamp and an id.
// Postgres keeps microseconds, so that is the precision the cursor carries.
func timeCursor(t time.Time, id uuid.UUID) string {
	raw := strconv.FormatInt(t.UnixMicro(), 10) + "|" + id.String()
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// parseTimeCursor reverses timeCursor. An empty cursor is the first page and
// returns ok false.
func parseTimeCursor(cursor string) (t time.Time, id uuid.UUID, ok bool, err error) {
	if cursor == "" {
		return time.Time{}, uuid.UUID{}, false, nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, uuid.UUID{}, false, models.ErrInvalidCursor
	}

	micros, rest, found := strings.Cut(string(raw), "|")
	if !found {
		return time.Time{}, uuid.UUID{}, false, models.ErrInvalidCursor
	}

	n, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		return time.Time{}, uuid.UUID{}, false, models.ErrInvalidCursor
	}

	id, err = uuid.Parse(rest)
	if err != nil {
		return time.Time{}, uuid.UUID{}, false, models.ErrInvalidCursor
	}

	return time.UnixMicro(n).UTC(), id, true, nil
}

// idCursor encodes a position in a list sorted by id alone.
func idCursor(id uuid.UUID) string {
	return base64.RawURLEncoding.EncodeToString([]byte(id.String()))
}

// parseIDCursor reverses idCursor.
func parseIDCursor(cursor string) (id uuid.UUID, ok bool, err error) {
	if cursor == "" {
		return uuid.UUID{}, false, nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return uuid.UUID{}, false, models.ErrInvalidCursor
	}

	id, err = uuid.Parse(string(raw))
	if err != nil {
		return uuid.UUID{}, false, models.ErrInvalidCursor
	}

	return id, true, nil
}
