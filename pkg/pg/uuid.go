package pg

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"uuid"

	"github.com/lib/pq"
)

// database/sql moves values in and out of the driver through a fixed set of
// standard library types, plus the driver.Valuer and sql.Scanner interfaces.
// uuid.UUID is an array type that implements neither, so a UUID cannot be
// handed to a query or scanned out of a row directly. Both directions go
// through the canonical text form, which is what Postgres accepts for, and
// returns from, a `uuid` column.

// UUID returns a destination that scans a Postgres uuid column into dst. A
// NULL column leaves dst as the Nil UUID.
func UUID(dst *uuid.UUID) sql.Scanner {
	return uuidScanner{dst: dst}
}

// NullUUID returns a destination that scans a nullable uuid column into dst,
// leaving it nil for NULL.
func NullUUID(dst **uuid.UUID) sql.Scanner {
	return nullUUIDScanner{dst: dst}
}

// UUIDArray returns a destination that scans a uuid[] column into dst.
func UUIDArray(dst *[]uuid.UUID) sql.Scanner {
	return uuidArrayScanner{dst: dst}
}

// UUIDs converts identifiers into a query argument for `= any($1::uuid[])`,
// which is how every batch read in the platform is phrased.
func UUIDs(ids []uuid.UUID) driver.Valuer {
	text := make([]string, len(ids))
	for i, id := range ids {
		text[i] = id.String()
	}

	return pq.StringArray(text)
}

// Nullable converts an optional identifier into a query argument.
func Nullable(id *uuid.UUID) any {
	if id == nil {
		return nil
	}

	return id.String()
}

type uuidScanner struct{ dst *uuid.UUID }

// Scan implements sql.Scanner. Drivers report a uuid column as either text or
// its raw bytes depending on the connection, so both are accepted.
func (s uuidScanner) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*s.dst = uuid.Nil()
		return nil
	case string:
		return parseInto(s.dst, value)
	case []byte:
		return parseInto(s.dst, string(value))
	default:
		return fmt.Errorf("cannot scan %T into a UUID", src)
	}
}

type nullUUIDScanner struct{ dst **uuid.UUID }

func (s nullUUIDScanner) Scan(src any) error {
	if src == nil {
		*s.dst = nil
		return nil
	}

	var id uuid.UUID
	if err := (uuidScanner{dst: &id}).Scan(src); err != nil {
		return err
	}
	*s.dst = &id

	return nil
}

type uuidArrayScanner struct{ dst *[]uuid.UUID }

func (s uuidArrayScanner) Scan(src any) error {
	var text pq.StringArray
	if err := text.Scan(src); err != nil {
		return fmt.Errorf("scanning uuid[]: %w", err)
	}

	ids := make([]uuid.UUID, len(text))
	for i, t := range text {
		if err := parseInto(&ids[i], t); err != nil {
			return err
		}
	}
	*s.dst = ids

	return nil
}

func parseInto(dst *uuid.UUID, text string) error {
	parsed, err := uuid.Parse(text)
	if err != nil {
		return fmt.Errorf("scanning UUID %q: %w", text, err)
	}

	*dst = parsed
	return nil
}
