// Package analytics is the published contract of the analytics module.
//
// analytics publishes no events, and nothing on its ingest path calls a port:
// a per-event cross-module call at heartbeat volume would be the single worst
// decision available in this design.
package analytics

import "context"

// Port is the interface video holds for analytics.
type Port interface {
	GetRealtimeViews(
		ctx context.Context,
		req *GetRealtimeViewsRequest,
	) (*GetRealtimeViewsResponse, error)
}
