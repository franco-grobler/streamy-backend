// Package analytics is the creator's studio: how many people watched, for
// how long, where they came from and where they stopped. It ingests the
// platform's highest-volume event stream into an append-only store, reduces
// it to rollups on a schedule, and answers creators' questions over those
// rollups. See docs/design/analytics.md.
//
// The root package holds the module's configuration and telemetry; the
// module itself is assembled in internal/analytics/module.
package analytics
