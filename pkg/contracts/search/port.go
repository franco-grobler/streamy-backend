// Package search is the published contract of the search module.
//
// Query is provided and, today, unconsumed. recommendations cannot call it,
// because search calls recommendations on the suggest path and the port graph
// must stay acyclic. It is documented rather than deleted, since the cheapest
// moment to define a port is before something needs it. search publishes no
// events: an index is derived, and nothing downstream depends on it.
package search

import "context"

// Port is the interface a future consumer would hold for search.
type Port interface {
	Query(ctx context.Context, req *QueryRequest) (*QueryResponse, error)
}
