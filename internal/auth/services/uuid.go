package services

import (
	"database/sql"
	"fmt"
	"uuid"
)

// database/sql moves values in and out of the driver through a fixed set of
// standard library types, plus the driver.Valuer and sql.Scanner interfaces.
// uuid.UUID is an array type that implements neither, so a UUID cannot be
// handed to a query or scanned out of a row directly.
//
// Both directions therefore go through the canonical text form, which is what
// Postgres accepts for, and returns from, a `uuid` column. Query arguments
// call UUID.String at the call site; column values come back through
// uuidColumn below.

// uuidColumn returns a destination that scans a Postgres uuid column into dst.
// A NULL column leaves dst as the Nil UUID.
func uuidColumn(dst *uuid.UUID) sql.Scanner {
	return uuidScanner{dst: dst}
}

// uuidScanner adapts a *uuid.UUID to sql.Scanner.
type uuidScanner struct {
	dst *uuid.UUID
}

// Scan implements sql.Scanner. Drivers report a uuid column as either text or
// its raw bytes depending on the connection, so both are accepted.
func (s uuidScanner) Scan(src any) error {
	switch value := src.(type) {
	case nil:
		*s.dst = uuid.Nil()
		return nil
	case string:
		return s.parse(value)
	case []byte:
		return s.parse(string(value))
	default:
		return fmt.Errorf("cannot scan %T into a UUID", src)
	}
}

// parse stores the UUID that text represents.
func (s uuidScanner) parse(text string) error {
	parsed, err := uuid.Parse(text)
	if err != nil {
		return fmt.Errorf("scanning UUID %q: %w", text, err)
	}

	*s.dst = parsed
	return nil
}
