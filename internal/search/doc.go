// Package search answers queries over everything the platform publishes:
// videos, channels and playlists. Its index is a projection built entirely
// from other modules' events, in PostgreSQL full-text search. See
// docs/design/search.md.
//
// The root package holds the module's configuration and telemetry; the
// module itself is assembled in internal/search/module.
package search
