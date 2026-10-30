// Package playback is the published contract of the playback module.
//
// playback provides no port: nothing else in the platform needs to ask it a
// synchronous question, so there is no Port interface here. What it produces
// it publishes, including the platform's one definition of a view.
package playback

// Subjects playback publishes on, each carrying the payload named after it.
const (
	// SubjectSessionStarted carries a PlaybackSessionStarted.
	SubjectSessionStarted = "streamy.playback.session.started"
	// SubjectHeartbeatRecorded carries a PlaybackHeartbeatRecorded. It is the
	// firehose, and each message batches several heartbeats.
	SubjectHeartbeatRecorded = "streamy.playback.heartbeat.recorded"
	// SubjectViewRecorded carries a PlaybackViewRecorded, once per session.
	SubjectViewRecorded = "streamy.playback.view.recorded"
)
