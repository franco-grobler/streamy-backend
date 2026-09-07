package models

import "uuid"

// Model Basic database model with an ID field.
//
// ID is a UUIDv7 rather than a sequence value. The leading timestamp keeps
// generated identifiers ordered, so a primary key index built on one retains
// the insert locality that an auto-incrementing key gives, without a round
// trip to the database to find out what the key was.
type Model struct {
	ID uuid.UUID
}
