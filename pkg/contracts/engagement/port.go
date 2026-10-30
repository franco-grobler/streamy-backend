// Package engagement is the published contract of the engagement module:
// counters and a viewer's own interactions for hydrating a page, the paginated
// subscriber walk behind notification fan-out, and the rating and subscription
// events.
package engagement

import "context"

// Port is the interface other modules hold for engagement. GetSubscriberIDs is
// the one port in the platform with an unbounded result, so it is walked a
// page at a time rather than batched.
type Port interface {
	GetVideoStats(ctx context.Context, req *GetVideoStatsRequest) (*GetVideoStatsResponse, error)
	GetViewerState(
		ctx context.Context,
		req *GetViewerStateRequest,
	) (*GetViewerStateResponse, error)
	GetSubscriberIDs(
		ctx context.Context,
		req *GetSubscriberIDsRequest,
	) (*GetSubscriberIDsResponse, error)
}

// Subjects engagement publishes on, each carrying the payload named after it.
const (
	// SubjectRatingChanged carries an EngagementRatingChanged.
	SubjectRatingChanged = "streamy.engagement.rating.changed"
	// SubjectSubscriptionCreated carries an EngagementSubscriptionCreated.
	SubjectSubscriptionCreated = "streamy.engagement.subscription.created"
	// SubjectSubscriptionDeleted carries an EngagementSubscriptionDeleted.
	SubjectSubscriptionDeleted = "streamy.engagement.subscription.deleted"
)
