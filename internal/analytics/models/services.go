package models

import (
	"context"
	"time"
	"uuid"

	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// Reports is what the HTTP handlers depend on: authorisation against the
// owning channel, the reporting queries over the rollups, and the beacon
// intake.
type Reports interface {
	// Period interprets a report's period and granularity.
	Period(ctx context.Context, from, to time.Time, g Granularity) (Period, error)
	// AuthorizeChannel succeeds when user owns channel.
	AuthorizeChannel(ctx context.Context, user, channel uuid.UUID) error
	// AuthorizeVideo succeeds when user owns the video's channel, and
	// returns the video.
	AuthorizeVideo(ctx context.Context, user, video uuid.UUID) (*videocontract.Video, error)
	// Videos labels videos; it degrades to none.
	Videos(ctx context.Context, ids []uuid.UUID) map[uuid.UUID]*videocontract.Video

	ChannelOverview(ctx context.Context, channel uuid.UUID, p Period) ([]Point, Totals, error)
	ChannelVideos(
		ctx context.Context,
		channel uuid.UUID,
		p Period,
		by Sort,
		after *VideoCursor,
		limit int,
	) ([]VideoPerformance, bool, error)
	ChannelSubscribers(ctx context.Context, channel uuid.UUID, p Period) ([]Point, int64, error)
	ChannelRealtime(ctx context.Context, channel uuid.UUID) (Realtime, error)

	VideoOverview(ctx context.Context, video uuid.UUID, p Period) ([]Point, Totals, error)
	Retention(ctx context.Context, video uuid.UUID, p Period, duration int32) (Retention, error)
	TrafficSources(ctx context.Context, video uuid.UUID, p Period) ([]Count, error)
	Demographics(ctx context.Context, video uuid.UUID, p Period) (Demographics, error)

	// RecordBeacons takes a client's beacons into the ingest buffer.
	RecordBeacons(
		ctx context.Context,
		caller *uuid.UUID,
		client string,
		beacons []Beacon,
	) (accepted, rejected int, err error)
}
