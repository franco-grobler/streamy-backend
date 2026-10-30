// Package transcode is the published contract of the transcode module: job
// status for the creator's studio, the rendition set for playback, and the job
// lifecycle events.
//
// transcode consumes no port. Everything it needs arrives in an event or in
// object storage, which is what lets it be scaled and deployed independently.
package transcode

import "context"

// Port is the interface video and playback hold for transcode.
type Port interface {
	GetJobStatus(ctx context.Context, req *GetJobStatusRequest) (*GetJobStatusResponse, error)
	GetRenditions(ctx context.Context, req *GetRenditionsRequest) (*GetRenditionsResponse, error)
}

// Subjects transcode publishes on, each carrying the payload named after it.
const (
	// SubjectJobStarted carries a TranscodeJobStarted.
	SubjectJobStarted = "streamy.transcode.job.started"
	// SubjectJobProgressed carries a TranscodeJobProgressed. Throttled to at
	// most one message per job every few seconds.
	SubjectJobProgressed = "streamy.transcode.job.progressed"
	// SubjectJobCompleted carries a TranscodeJobCompleted.
	SubjectJobCompleted = "streamy.transcode.job.completed"
	// SubjectJobFailed carries a TranscodeJobFailed.
	SubjectJobFailed = "streamy.transcode.job.failed"
)
