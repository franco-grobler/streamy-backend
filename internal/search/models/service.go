package models

import (
	"context"
	"time"
	"uuid"
)

// SearchService is what the module's handlers depend on.
type SearchService interface {
	// Search runs a query and hydrates the page. viewer is nil for an
	// anonymous caller.
	Search(ctx context.Context, q Query, viewer *uuid.UUID) (*Results, error)
	// Suggest completes a prefix from the query log, ordered for the viewer
	// when they are signed in and the ranking answers in time.
	Suggest(ctx context.Context, prefix string, limit int, viewer *uuid.UUID) (*Suggestions, error)
	// Reindex queues a rebuild; ErrReindexRunning if one is already queued or
	// running.
	Reindex(ctx context.Context, only *EntityType, since *time.Time) (*ReindexJob, error)
	// GetDocument returns the indexed document for an entity, with its index
	// state; ErrNotFound if nothing is indexed under it.
	GetDocument(ctx context.Context, id uuid.UUID) (*Document, error)
}
