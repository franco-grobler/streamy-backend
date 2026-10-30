package models

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"uuid"
)

// JobState is where a job is in its lifecycle. An expired lease returns the
// job to queued, so expired is a transition rather than a state.
type JobState string

// The job states, in lifecycle order.
const (
	JobQueued    JobState = "queued"
	JobLeased    JobState = "leased"
	JobProbing   JobState = "probing"
	JobEncoding  JobState = "encoding"
	JobPackaging JobState = "packaging"
	JobCompleted JobState = "completed"
	JobFailed    JobState = "failed"
)

// Terminal reports whether no worker will touch a job in this state again.
func (s JobState) Terminal() bool { return s == JobCompleted || s == JobFailed }

// TaskState is where one rendition within a job is.
type TaskState string

// The task states.
const (
	TaskPending   TaskState = "pending"
	TaskRunning   TaskState = "running"
	TaskCompleted TaskState = "completed"
	TaskFailed    TaskState = "failed"
)

// Job is one video's encoding work.
type Job struct {
	ID          uuid.UUID
	VideoID     uuid.UUID
	ChannelID   *uuid.UUID
	SourceKey   string
	Profiles    []string
	State       JobState
	Progress    float32
	Attempts    int
	MaxAttempts int
	WorkerID    string
	LeaseExpiry *time.Time
	Failure     string
	Probe       *MediaProbe
	// TraceHeader is the propagation header of the upload that caused the
	// job.
	TraceHeader     map[string]string
	HLSManifestKey  string
	DASHManifestKey string
	QueuedAt        time.Time
	LeasedAt        *time.Time
	StartedAt       *time.Time
	CompletedAt     *time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time

	// Tasks and Renditions are loaded only where a caller asks for detail.
	Tasks      []Task
	Renditions []Rendition
}

// Task is one rendition within a job: the unit that is retried.
type Task struct {
	ID          uuid.UUID
	JobID       uuid.UUID
	Profile     string
	State       TaskState
	Progress    float32
	Attempts    int
	Failure     string
	StartedAt   *time.Time
	CompletedAt *time.Time
}

// Rendition is a finished variant.
type Rendition struct {
	ID         uuid.UUID
	JobID      uuid.UUID
	Profile    string
	Width      int
	Height     int
	BitrateBps int64
	VideoCodec string
	AudioCodec string
	// Codecs is the RFC 6381 codecs attribute, e.g. "avc1.4d401f,mp4a.40.2".
	Codecs string
	// ObjectKey is the variant playlist; its segments sit beside it.
	ObjectKey       string
	DurationSeconds float64
	SizeBytes       int64
}

// MediaProbe is what a file turned out to be.
type MediaProbe struct {
	DurationSeconds float64 `json:"durationSeconds"`
	Width           int     `json:"width"`
	Height          int     `json:"height"`
	FrameRate       float64 `json:"frameRate"`
	VideoCodec      string  `json:"videoCodec"`
	AudioCodec      string  `json:"audioCodec,omitempty"`
	// Codecs is the RFC 6381 string of the streams, when ffprobe knows it.
	Codecs     string `json:"codecs,omitempty"`
	BitrateBps int64  `json:"bitrateBps"`
	SizeBytes  int64  `json:"sizeBytes"`
}

// HasAudio reports whether the file carries an audio stream.
func (p MediaProbe) HasAudio() bool { return p.AudioCodec != "" }

// Lease is a worker's hold on a job. The attempt is part of it, so a worker
// whose lease expired and was re-leased, even to the same worker slot, can no
// longer act on the job.
type Lease struct {
	JobID    uuid.UUID
	WorkerID string
	Attempt  int
}

// Queue summarises the backlog.
type Queue struct {
	Depth          int64
	InFlight       int64
	OldestQueuedAt *time.Time
	// Jobs are the in-flight jobs, most recently leased first.
	Jobs []Job
}

// NewJob describes a job to enqueue.
type NewJob struct {
	VideoID     uuid.UUID
	ChannelID   *uuid.UUID
	SourceKey   string
	Profiles    []string
	MaxAttempts int
	TraceHeader map[string]string
	// Force creates a job even when a finished one exists. A live job is
	// still returned as it is: a video has at most one.
	Force bool
}

// Errors the job store reports.
var (
	// ErrNotFound is a job that does not exist.
	ErrNotFound = errors.New("transcode: job not found")
	// ErrFinished is a job already completed or failed.
	ErrFinished = errors.New("transcode: job already finished")
	// ErrLeaseLost is a worker that no longer holds the lease it acted
	// under: it expired and was reclaimed, or the job was cancelled or
	// deleted.
	ErrLeaseLost = errors.New("transcode: lease lost")
	// ErrVideoDeleted refuses a job for a video already deleted.
	ErrVideoDeleted = errors.New("transcode: video deleted")
)

// Outcome is what happened to a job when an attempt failed.
type Outcome struct {
	// Requeued is true when the job will be retried; false when it failed
	// for good.
	Requeued bool
	Attempts int
}

// Expired is a job whose lease ran out.
type Expired struct {
	JobID    uuid.UUID
	VideoID  uuid.UUID
	Attempts int
	Requeued bool
}

// JobStore is the transcode schema, for the handlers, the port and the
// workers.
type JobStore interface {
	// Enqueue creates a job unless the video already has one, in which case
	// it returns that one and created is false. A nil tx runs in a
	// transaction of its own; consumers pass theirs, so the job and the
	// processed event commit together.
	Enqueue(ctx context.Context, tx *sql.Tx, job NewJob) (j *Job, created bool, err error)
	// Get loads a job with its tasks and renditions.
	Get(ctx context.Context, id uuid.UUID) (*Job, error)
	// Latest is the video's most recent job, or ErrNotFound.
	Latest(ctx context.Context, videoID uuid.UUID) (*Job, error)
	// LatestCompleted is the video's most recent completed job with its
	// renditions, or ErrNotFound.
	LatestCompleted(ctx context.Context, videoID uuid.UUID) (*Job, error)
	// Cancel fails a live job.
	Cancel(ctx context.Context, id uuid.UUID, reason string) (*Job, error)
	// Queue summarises the backlog.
	Queue(ctx context.Context, limit int) (*Queue, error)
	// DepthByProfile counts the queued work per ladder rung.
	DepthByProfile(ctx context.Context) (map[string]int64, error)
}

// Worker is what a worker does with the store while holding a lease.
type Worker interface {
	// Lease claims the next queued job, or returns nil when there is none.
	Lease(ctx context.Context, workerID string, lease time.Duration) (*Job, error)
	// Renew extends a lease, or reports ErrLeaseLost.
	Renew(ctx context.Context, l Lease, lease time.Duration) error
	// Release hands a lease back without spending the attempt, for a worker
	// shutting down mid-job.
	Release(ctx context.Context, l Lease) error
	// Reap returns jobs with expired leases to the queue, or fails those that
	// have used their attempts.
	Reap(ctx context.Context) ([]Expired, error)
	// SetState moves a leased job between its working states.
	SetState(ctx context.Context, l Lease, state JobState, progress float32) error
	// SetProbe records the probe and the truncated ladder, and creates the
	// job's tasks.
	SetProbe(ctx context.Context, l Lease, probe MediaProbe, profiles []string) ([]Task, error)
	// Progress records progress, publishing job.progressed when publish is
	// set.
	Progress(ctx context.Context, l Lease, state JobState, progress float32, publish bool) error
	// StartTask marks a task running.
	StartTask(ctx context.Context, l Lease, taskID uuid.UUID) error
	// CompleteTask records a task's rendition.
	CompleteTask(ctx context.Context, l Lease, taskID uuid.UUID, r Rendition) error
	// FailTask records why a task failed.
	FailTask(ctx context.Context, l Lease, taskID uuid.UUID, reason string) error
	// Renditions lists a job's finished renditions, lowest rung first.
	Renditions(ctx context.Context, jobID uuid.UUID) ([]Rendition, error)
	// Complete finishes a job and publishes job.completed.
	Complete(ctx context.Context, l Lease, hlsKey, dashKey string) error
	// Fail ends an attempt. A permanent failure, or the last attempt, fails
	// the job and publishes job.failed; otherwise it is requeued after
	// backoff.
	Fail(
		ctx context.Context,
		l Lease,
		reason string,
		permanent bool,
		backoff time.Duration,
	) (Outcome, error)
}

// Purger is the deletion side of the store.
type Purger interface {
	// DeleteVideo removes a video's jobs and records it as deleted.
	DeleteVideo(ctx context.Context, tx *sql.Tx, videoID uuid.UUID) error
	// PendingPurges lists deleted videos whose objects are due for removal.
	PendingPurges(ctx context.Context, olderThan time.Duration, limit int) ([]uuid.UUID, error)
	// MarkPurged records that a video's objects are gone.
	MarkPurged(ctx context.Context, videoID uuid.UUID) error
}
