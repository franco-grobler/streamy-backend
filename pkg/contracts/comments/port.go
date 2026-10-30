// Package comments is the published contract of the comments module: comment
// counts for cards, and the comment lifecycle events.
package comments

import "context"

// Port is the interface video and feed hold for comments.
type Port interface {
	GetCommentCounts(
		ctx context.Context,
		req *GetCommentCountsRequest,
	) (*GetCommentCountsResponse, error)
}

// Subjects comments publishes on, each carrying the payload named after it.
const (
	// SubjectCommentCreated carries a CommentsCommentCreated. It fires on
	// publication, not on writing, so a held comment is not announced.
	SubjectCommentCreated = "streamy.comments.comment.created"
	// SubjectCommentDeleted carries a CommentsCommentDeleted.
	SubjectCommentDeleted = "streamy.comments.comment.deleted"
	// SubjectCommentFlagged carries a CommentsCommentFlagged.
	SubjectCommentFlagged = "streamy.comments.comment.flagged"
)
