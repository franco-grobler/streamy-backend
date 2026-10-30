// Package recommendations is the published contract of the recommendations
// module: ranking, suggestion ordering, viewer signals and suppressions.
//
// recommendations consumes no port and publishes no event. Everything it ranks
// on arrives in an event, which is why streamy.video.published carries the
// fields a ranking needs rather than just an identifier.
package recommendations

import "context"

// Port is the interface feed, search and notifications hold for
// recommendations. It must never come to depend on search, which already calls
// RankSuggestions: a cycle would make the two services runtime dependencies of
// each other on their hot paths.
type Port interface {
	Recommend(ctx context.Context, req *RecommendRequest) (*RecommendResponse, error)
	RankSuggestions(
		ctx context.Context,
		req *RankSuggestionsRequest,
	) (*RankSuggestionsResponse, error)
	GetViewerSignals(
		ctx context.Context,
		req *GetViewerSignalsRequest,
	) (*GetViewerSignalsResponse, error)
	SetSuppression(
		ctx context.Context,
		req *SetSuppressionRequest,
	) (*SetSuppressionResponse, error)
	ClearSuppression(
		ctx context.Context,
		req *ClearSuppressionRequest,
	) (*ClearSuppressionResponse, error)
}
