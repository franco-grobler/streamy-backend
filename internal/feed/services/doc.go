// Package services implements the feed module: the builder that ranks
// through recommendations and hydrates a page with one batched call per
// provider, degrading rather than failing, and the Postgres page cache.
package services
