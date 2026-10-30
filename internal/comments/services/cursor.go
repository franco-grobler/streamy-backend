package services

import (
	"encoding/base64"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/comments/models"
)

// Cursors are opaque base64url over a tag naming the ordering, the sort key
// and the row's UUID, never an offset. The tag stops a cursor from one order
// being used against another.

// position is a decoded cursor.
type position struct {
	pinned bool
	// key is the score for relevance and Unix microseconds otherwise.
	key int64
	id  uuid.UUID
}

func encodeCursor(tag string, p position) string {
	pinned := "0"
	if p.pinned {
		pinned = "1"
	}

	raw := strings.Join([]string{tag, pinned, strconv.FormatInt(p.key, 10), p.id.String()}, "|")
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeCursor reverses encodeCursor for tag. An empty cursor is the first
// page and returns nil.
func decodeCursor(tag, cursor string) (*position, error) {
	if cursor == "" {
		return nil, nil
	}

	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, models.ErrInvalidCursor
	}

	parts := strings.Split(string(raw), "|")
	if len(parts) != 4 || parts[0] != tag || (parts[1] != "0" && parts[1] != "1") {
		return nil, models.ErrInvalidCursor
	}

	key, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return nil, models.ErrInvalidCursor
	}

	id, err := uuid.Parse(parts[3])
	if err != nil {
		return nil, models.ErrInvalidCursor
	}

	return &position{pinned: parts[1] == "1", key: key, id: id}, nil
}

func micros(t time.Time) int64 { return t.UnixMicro() }

func fromMicros(n int64) time.Time { return time.UnixMicro(n).UTC() }
