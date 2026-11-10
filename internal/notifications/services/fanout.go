package services

import (
	"context"
	"database/sql"
	"errors"
	"time"
	"uuid"

	"github.com/franco-grobler/streamy-backend/internal/notifications"
	"github.com/franco-grobler/streamy-backend/internal/notifications/models"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/pg"
)

// Job is a publication being fanned out.
type Job struct {
	ID        uuid.UUID
	VideoID   uuid.UUID
	ChannelID uuid.UUID
	// CategoryID feeds the personalised filter; nil when uncategorised.
	CategoryID *uuid.UUID
	Cursor     string
	// Leases is how often the job has been claimed, this claim included.
	Leases     int
	Pages      int
	Recipients int64
	Filtered   int64
	OccurredAt time.Time
	// Owner is the lease holder; the cursor only advances under it.
	Owner string
	// Resumed is true when this claim took the job from a worker whose lease
	// lapsed.
	Resumed bool
	// ageRestricted is whether the video is age-restricted, read from video
	// on the claim's first page; nil until then.
	ageRestricted *bool
}

// OnVideoPublished creates the fan-out job for a publication. It is
// idempotent on the video: a redelivery, or a video.deleted that arrived
// first and left a cancelled job behind, finds the existing row and stops.
// Only public videos are announced; an unlisted one is not for subscribers.
func (s *Service) OnVideoPublished(
	ctx context.Context,
	tx *sql.Tx,
	msg bus.Message,
	p *videocontract.VideoPublished,
) error {
	video, ok1 := parseID(p.GetVideoId())
	channel, ok2 := parseID(p.GetChannelId())
	if !ok1 || !ok2 {
		s.logger.WarnContext(ctx, "video.published names no valid video or channel",
			"video_id", p.GetVideoId(), "channel_id", p.GetChannelId())
		return nil
	}
	if p.GetVisibility() != videocontract.Visibility_VISIBILITY_PUBLIC {
		return nil
	}

	res, err := tx.ExecContext(ctx, `insert into notification.fanout_jobs
			(id, video_id, channel_id, category_id, occurred_at, created_at)
		values ($1, $2, $3, $4, $5, $6) on conflict (video_id) do nothing`,
		uuid.NewV7().String(), video.String(), channel.String(),
		pg.Nullable(optionalID(p.GetCategoryId())), occurredAt(p.GetOccurredAt(), msg), s.clock())
	if err != nil {
		return wrap("create fan-out job", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		s.nudge()
	}

	return nil
}

// nudge wakes an idle fan-out worker. The job may not be committed yet; a
// worker that finds nothing simply waits for its next poll.
func (s *Service) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ClaimJob leases the oldest runnable job: one never started, or one whose
// worker's lease has lapsed. It returns nil when there is none. Claims use
// SKIP LOCKED, so workers across instances share the queue.
func (s *Service) ClaimJob(ctx context.Context) (*Job, error) {
	now := s.clock()
	owner := s.instance + "/" + uuid.NewV7().String()

	j := Job{Owner: owner}
	var (
		previous string
		category *uuid.UUID
	)
	err := s.db.QueryRowContext(ctx, `with candidate as (
			select id, state from notification.fanout_jobs
			where state = 'pending' or (state = 'running' and lease_expires_at < $1)
			order by created_at limit 1 for update skip locked
		)
		update notification.fanout_jobs j
		set state = 'running', lease_owner = $2, lease_expires_at = $3, leases = leases + 1
		from candidate where j.id = candidate.id
		returning j.id, j.video_id, j.channel_id, j.category_id, j.cursor, j.leases, j.pages,
			j.recipients, j.filtered, j.occurred_at, candidate.state`,
		now, owner, now.Add(s.config.Fanout.Lease),
	).Scan(pg.UUID(&j.ID), pg.UUID(&j.VideoID), pg.UUID(&j.ChannelID), pg.NullUUID(&category),
		&j.Cursor, &j.Leases, &j.Pages, &j.Recipients, &j.Filtered, &j.OccurredAt, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, wrap("claim fan-out job", err)
	}
	j.CategoryID = category
	j.OccurredAt = j.OccurredAt.UTC()

	if previous == "running" {
		j.Resumed = true
		notifications.FanoutResumptions.Add(ctx, 1)
		s.logger.InfoContext(ctx, "resuming a fan-out whose worker died", "job_id", j.ID,
			"video_id", j.VideoID, "cursor", j.Cursor, "pages", j.Pages)
	}

	return &j, nil
}

// release hands a job back after a failure that is not its fault, such as
// engagement being unreachable, so the next claim is not counted as a
// resumption.
func (s *Service) release(ctx context.Context, j *Job) error {
	_, err := s.db.ExecContext(context.WithoutCancel(ctx), `update notification.fanout_jobs
		set state = 'pending', lease_owner = null, lease_expires_at = null
		where id = $1 and lease_owner = $2 and state = 'running'`, j.ID.String(), j.Owner)

	return wrap("release fan-out job", err)
}

// errLeaseLost reports that a job moved on without this worker: its lease
// lapsed and another took it, or the video was deleted.
var errLeaseLost = errors.New("notifications: fan-out lease lost")

// RunJob works a claimed job a page at a time until it completes, its lease
// is lost, or a page fails. A failed page releases the job for a later
// attempt at the same cursor.
func (s *Service) RunJob(ctx context.Context, j *Job) error {
	for {
		done, err := s.FanoutPage(ctx, j)
		if errors.Is(err, errLeaseLost) {
			s.logger.InfoContext(ctx, "fan-out lease lost", "job_id", j.ID)
			return nil
		}
		if err != nil {
			if relErr := s.release(ctx, j); relErr != nil {
				return errors.Join(err, relErr)
			}
			return err
		}
		if done {
			return nil
		}
	}
}

// FanoutPage processes the next page of a claimed job: one GetSubscriberIDs
// call, one filter, and one transaction that writes the page's
// notifications, advances the cursor, renews the lease and publishes one
// notification.sent. It reports whether the job is complete.
//
// The cursor advance is conditional on the cursor and lease the worker
// started from, so a worker whose lease lapsed mid-page writes nothing, and
// the inbox's uniqueness on recipient, kind and subject catches what a lost
// cursor would otherwise duplicate.
func (s *Service) FanoutPage(ctx context.Context, j *Job) (bool, error) {
	page, err := s.ports.Engagement.GetSubscriberIDs(
		ctx,
		&engagementcontract.GetSubscriberIDsRequest{
			ChannelId: j.ChannelID.String(),
			Cursor:    j.Cursor,
			Limit:     int32(min(s.config.Fanout.PageSize, 1<<31-1)),
		},
	)
	if err != nil {
		return false, wrap("get subscriber ids", err)
	}

	subscribers := make([]uuid.UUID, 0, len(page.GetSubscriberIds()))
	for _, raw := range page.GetSubscriberIds() {
		if id, ok := parseID(raw); ok {
			subscribers = append(subscribers, id)
		}
	}

	recipients, suppressed, err := s.filterPage(ctx, j, subscribers)
	if err != nil {
		return false, err
	}
	recipients, restricted, err := s.dropRestricted(ctx, j, recipients)
	if err != nil {
		return false, err
	}
	suppressed += restricted

	next := page.GetNextCursor()
	done := next == ""

	var written int
	for attempt := 1; ; attempt++ {
		written, err = s.commitPage(ctx, j, recipients, suppressed, next)
		// Two pages writing overlapping recipients' counters can deadlock;
		// the loser is retried rather than releasing the job.
		if err == nil || !isRetryable(err) || attempt == 3 {
			break
		}
	}
	if err != nil {
		return false, err
	}

	j.Cursor = next
	j.Pages++
	j.Recipients += int64(written)
	j.Filtered += int64(suppressed)

	if done {
		notifications.FanoutDuration.Record(ctx, s.clock().Sub(j.OccurredAt).Seconds())
		notifications.FanoutSize.Record(ctx, j.Recipients)
		notifications.FanoutPages.Record(ctx, int64(j.Pages))
	}

	return done, nil
}

// commitPage writes one page and advances the job in one transaction,
// returning how many notifications were new.
func (s *Service) commitPage(
	ctx context.Context,
	j *Job,
	recipients []uuid.UUID,
	suppressed int,
	next string,
) (int, error) {
	done := next == ""

	var written int
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		now := s.clock()
		res, err := tx.ExecContext(ctx, `update notification.fanout_jobs set
				cursor = $4, pages = pages + 1, recipients = recipients + $5,
				filtered = filtered + $6, lease_expires_at = $7,
				state = case when $8 then 'completed' else state end,
				completed_at = case when $8 then $9::timestamptz else completed_at end
			where id = $1 and lease_owner = $2 and cursor = $3 and state = 'running'`,
			j.ID.String(), j.Owner, j.Cursor, next, len(recipients), suppressed,
			now.Add(s.config.Fanout.Lease), done, now)
		if err != nil {
			return wrap("advance fan-out cursor", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errLeaseLost
		}

		video, channel := j.VideoID, j.ChannelID
		drafts := make([]draft, len(recipients))
		for i, r := range recipients {
			drafts[i] = draft{
				recipient: r, kind: models.KindVideoPublished, subject: video,
				video: &video, channel: &channel, job: &j.ID,
			}
		}
		counts, err := s.write(ctx, tx, drafts)
		if err != nil {
			return err
		}
		written = counts[models.KindVideoPublished]

		return s.enqueueSent(ctx, tx, sent{
			kind: models.KindVideoPublished, subject: video, channel: &channel, job: &j.ID,
			count: written,
		})
	})

	return written, err
}

// filterPage drops the subscribers on a page who should not hear about the
// publication: those at level none, those who opted out of the kind, and
// those at personalised whose viewer signals show no interest in the
// channel or the video's category. It returns the recipients and how many
// were suppressed.
func (s *Service) filterPage(
	ctx context.Context,
	j *Job,
	subscribers []uuid.UUID,
) ([]uuid.UUID, int, error) {
	if len(subscribers) == 0 {
		return nil, 0, nil
	}

	rows, err := s.db.QueryContext(ctx, `select u.id,
			coalesce(s.level, p.default_level, $3),
			coalesce((p.kinds ->> $4)::boolean, true)
		from unnest($1::uuid[]) with ordinality as u (id, n)
		left join notification.subscriptions s on s.channel_id = $2 and s.user_id = u.id
		left join notification.preferences p on p.user_id = u.id
		order by u.n`,
		pg.UUIDs(subscribers), j.ChannelID.String(), string(models.DefaultLevel),
		string(models.KindVideoPublished))
	if err != nil {
		return nil, 0, wrap("read levels", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		recipients, personalised []uuid.UUID
		byLevel, byPreference    int
	)
	for rows.Next() {
		var (
			id    uuid.UUID
			level string
			wants bool
		)
		if err := rows.Scan(pg.UUID(&id), &level, &wants); err != nil {
			return nil, 0, wrap("read levels", err)
		}
		switch {
		case !wants:
			byPreference++
		case models.Level(level) == models.LevelNone:
			byLevel++
		case models.Level(level) == models.LevelPersonalised:
			personalised = append(personalised, id)
		default:
			recipients = append(recipients, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, wrap("read levels", err)
	}

	interested, uninterested := s.personalise(ctx, j, personalised)
	recipients = append(recipients, interested...)

	filtered(ctx, models.KindVideoPublished, "level", byLevel)
	filtered(ctx, models.KindVideoPublished, "preference", byPreference)
	filtered(ctx, models.KindVideoPublished, "personalised", uninterested)

	return recipients, byLevel + byPreference + uninterested, nil
}

// personalise splits personalised subscribers by interest, in one
// GetViewerSignals call for the page. A viewer is interested when they have
// no signals yet, or an affinity for the channel or the video's category.
// Without recommendations, or when it fails, everyone is interested: a
// notification too many is a better failure than a publication nobody
// hears about.
func (s *Service) personalise(ctx context.Context, j *Job, viewers []uuid.UUID) ([]uuid.UUID, int) {
	if len(viewers) == 0 {
		return nil, 0
	}
	if s.ports.Recommendations == nil {
		return viewers, 0
	}

	ids := make([]string, len(viewers))
	for i, v := range viewers {
		ids[i] = v.String()
	}
	res, err := s.ports.Recommendations.GetViewerSignals(ctx,
		&recommendationscontract.GetViewerSignalsRequest{ViewerIds: ids})
	if err != nil {
		s.logger.WarnContext(ctx, "fan-out page delivered unpersonalised", "job_id", j.ID,
			"error", err)
		return viewers, 0
	}

	channel := j.ChannelID.String()
	category := ""
	if j.CategoryID != nil {
		category = j.CategoryID.String()
	}

	var kept []uuid.UUID
	for i, v := range viewers {
		signals, ok := res.GetSignals()[ids[i]]
		if !ok || signals.GetCold() || hasAffinity(signals.GetChannels(), channel) ||
			(category != "" && hasAffinity(signals.GetCategories(), category)) {
			kept = append(kept, v)
		}
	}

	return kept, len(viewers) - len(kept)
}

func hasAffinity(list []*recommendationscontract.Affinity, id string) bool {
	for _, a := range list {
		if a.GetId() == id && a.GetWeight() > 0 {
			return true
		}
	}

	return false
}

// RunFanout is one fan-out worker: it claims and works jobs until ctx ends,
// waiting for a nudge or a poll when the queue is empty.
func (s *Service) RunFanout(ctx context.Context) {
	ticker := time.NewTicker(s.config.Fanout.Poll)
	defer ticker.Stop()

	for {
		for ctx.Err() == nil {
			j, err := s.ClaimJob(ctx)
			if err != nil {
				if ctx.Err() == nil {
					s.logger.ErrorContext(ctx, "claiming a fan-out job failed", "error", err)
				}
				break
			}
			if j == nil {
				break
			}
			if err := s.RunJob(ctx, j); err != nil && ctx.Err() == nil {
				s.logger.ErrorContext(ctx, "fan-out page failed; the job will be retried",
					"job_id", j.ID, "error", err)
				break
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}
