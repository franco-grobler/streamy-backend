package main

import (
	"database/sql"
	"fmt"
	"log/slog"

	"github.com/valkey-io/valkey-go"

	"github.com/franco-grobler/streamy-backend/internal/analytics"
	analyticsmodule "github.com/franco-grobler/streamy-backend/internal/analytics/module"
	"github.com/franco-grobler/streamy-backend/internal/auth"
	authmodule "github.com/franco-grobler/streamy-backend/internal/auth/module"
	"github.com/franco-grobler/streamy-backend/internal/comments"
	commentsmodule "github.com/franco-grobler/streamy-backend/internal/comments/module"
	"github.com/franco-grobler/streamy-backend/internal/engagement"
	engagementmodule "github.com/franco-grobler/streamy-backend/internal/engagement/module"
	"github.com/franco-grobler/streamy-backend/internal/feed"
	feedmodule "github.com/franco-grobler/streamy-backend/internal/feed/module"
	"github.com/franco-grobler/streamy-backend/internal/notifications"
	notificationsmodule "github.com/franco-grobler/streamy-backend/internal/notifications/module"
	"github.com/franco-grobler/streamy-backend/internal/playback"
	playbackmodule "github.com/franco-grobler/streamy-backend/internal/playback/module"
	"github.com/franco-grobler/streamy-backend/internal/playlists"
	playlistsmodule "github.com/franco-grobler/streamy-backend/internal/playlists/module"
	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	recommendationsmodule "github.com/franco-grobler/streamy-backend/internal/recommendations/module"
	"github.com/franco-grobler/streamy-backend/internal/search"
	searchmodule "github.com/franco-grobler/streamy-backend/internal/search/module"
	"github.com/franco-grobler/streamy-backend/internal/transcode"
	transcodemodule "github.com/franco-grobler/streamy-backend/internal/transcode/module"
	"github.com/franco-grobler/streamy-backend/internal/users"
	usersmodule "github.com/franco-grobler/streamy-backend/internal/users/module"
	"github.com/franco-grobler/streamy-backend/internal/video"
	videomodule "github.com/franco-grobler/streamy-backend/internal/video/module"
	monolithmigrations "github.com/franco-grobler/streamy-backend/migrations/monolith"
	"github.com/franco-grobler/streamy-backend/pkg/authn"
	"github.com/franco-grobler/streamy-backend/pkg/blob"
	"github.com/franco-grobler/streamy-backend/pkg/bus"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
	"github.com/franco-grobler/streamy-backend/pkg/resilience"
	"github.com/franco-grobler/streamy-backend/pkg/telemetry"
)

// migrations lists every module's migrations, in the order the monolith
// overlay needs them: a module's schema must exist before a constraint that
// references it.
func migrations() []migrate.Module {
	return []migrate.Module{
		authmodule.Migrations(),
		usersmodule.Migrations(),
		transcodemodule.Migrations(),
		videomodule.Migrations(),
		playbackmodule.Migrations(),
		engagementmodule.Migrations(),
		commentsmodule.Migrations(),
		recommendationsmodule.Migrations(),
		feedmodule.Migrations(),
		notificationsmodule.Migrations(),
		analyticsmodule.Migrations(),
		playlistsmodule.Migrations(),
		searchmodule.Migrations(),
		// The overlay comes last: its constraints reference module schemas.
		{Schema: "monolith", FS: monolithmigrations.FS()},
	}
}

// infra is the shared infrastructure every module is built on.
type infra struct {
	db     *sql.DB
	dsn    string
	bus    bus.Bus
	blob   blob.Store
	valkey valkey.Client
	logger func(module string) *slog.Logger
	// moduleTelemetry returns a module's providers; see telemetry.go.
	moduleTelemetry func(module string) telemetry.Providers
}

func (i infra) deps(module string, auth *authn.Authenticator) platform.Deps {
	providers := i.providers(module)

	return platform.Deps{
		DB:     i.db,
		DSN:    i.dsn,
		Bus:    bus.Scoped(i.bus, providers.Tracer, providers.Meter),
		Blob:   i.blob,
		Auth:   auth,
		Logger: i.logger(module),
		Valkey: i.valkey,

		Telemetry: providers,
	}
}

// wire constructs every module in the order of the port graph, handing each
// the local adapters of the modules it consumes. This is the only place the
// monolith differs from the micro-services build: there, each port is a gRPC
// client instead.
func wire(i infra) ([]platform.Module, error) {
	authMod, err := authmodule.New(auth.GetConfig(), i.deps("auth", nil))
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}

	// Tokens are verified against the key set auth signs with, offline, as
	// they will be against the published JWKS in micro-services.
	authenticator := authn.New(authMod.Verifier(), authMod.Issuer())

	usersMod, err := usersmodule.New(
		users.GetConfig(),
		i.deps("users", authenticator),
		usersmodule.Ports{
			Auth: authcontract.Resilient(authMod.Port(), i.port("users", "auth")),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("users: %w", err)
	}

	transcodeCfg, err := transcode.Load()
	if err != nil {
		return nil, err
	}
	transcodeMod, err := transcodemodule.New(
		transcodeCfg,
		i.deps("transcode", authenticator),
		transcodemodule.Ports{},
	)
	if err != nil {
		return nil, fmt.Errorf("transcode: %w", err)
	}

	videoCfg, err := video.Load()
	if err != nil {
		return nil, err
	}
	videoMod, err := videomodule.New(videoCfg, i.deps("video", authenticator), videomodule.Ports{
		Users:     userscontract.Resilient(usersMod.Port(), i.port("video", "users")),
		Transcode: transcodecontract.Resilient(transcodeMod.Port(), i.port("video", "transcode")),
	})
	if err != nil {
		return nil, fmt.Errorf("video: %w", err)
	}

	playbackCfg, err := playback.Load()
	if err != nil {
		return nil, err
	}
	playbackMod, err := playbackmodule.New(
		playbackCfg,
		i.deps("playback", authenticator),
		playbackmodule.Ports{
			Video: videocontract.Resilient(videoMod.Port(), i.port("playback", "video")),
			Transcode: transcodecontract.Resilient(
				transcodeMod.Port(),
				i.port("playback", "transcode"),
			),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("playback: %w", err)
	}

	engagementMod, err := engagementmodule.New(
		engagement.GetConfig(),
		i.deps("engagement", authenticator),
		engagementmodule.Ports{
			Video: videocontract.Resilient(videoMod.Port(), i.port("engagement", "video")),
			Users: userscontract.Resilient(usersMod.Port(), i.port("engagement", "users")),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("engagement: %w", err)
	}

	commentsMod, err := commentsmodule.New(
		comments.GetConfig(),
		i.deps("comments", authenticator),
		commentsmodule.Ports{
			Users: userscontract.Resilient(usersMod.Port(), i.port("comments", "users")),
			Video: videocontract.Resilient(videoMod.Port(), i.port("comments", "video")),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("comments: %w", err)
	}

	recommendationsCfg, err := recommendations.Load()
	if err != nil {
		return nil, err
	}
	recommendationsMod, err := recommendationsmodule.New(recommendationsCfg,
		i.deps("recommendations", authenticator), recommendationsmodule.Ports{})
	if err != nil {
		return nil, fmt.Errorf("recommendations: %w", err)
	}

	feedCfg, err := feed.Load()
	if err != nil {
		return nil, err
	}
	feedMod, err := feedmodule.New(feedCfg, i.deps("feed", authenticator), feedmodule.Ports{
		Recommendations: recommendationscontract.Resilient(
			recommendationsMod.Port(),
			i.port("feed", "recommendations"),
		),
		Video: videocontract.Resilient(videoMod.Port(), i.port("feed", "video")),
		Users: userscontract.Resilient(usersMod.Port(), i.port("feed", "users")),
		Engagement: engagementcontract.Resilient(
			engagementMod.Port(),
			i.port("feed", "engagement"),
		),
		Comments: commentscontract.Resilient(commentsMod.Port(), i.port("feed", "comments")),
	})
	if err != nil {
		return nil, fmt.Errorf("feed: %w", err)
	}

	notificationsCfg, err := notifications.Load()
	if err != nil {
		return nil, err
	}
	notificationsMod, err := notificationsmodule.New(notificationsCfg,
		i.deps("notifications", authenticator), notificationsmodule.Ports{
			Users: userscontract.Resilient(
				usersMod.Port(),
				i.port("notifications", "users"),
			),
			Video: videocontract.Resilient(
				videoMod.Port(),
				i.port("notifications", "video"),
			),
			Engagement: engagementcontract.Resilient(
				engagementMod.Port(),
				i.port("notifications", "engagement"),
			),
			Recommendations: recommendationscontract.Resilient(
				recommendationsMod.Port(),
				i.port("notifications", "recommendations"),
			),
		})
	if err != nil {
		return nil, fmt.Errorf("notifications: %w", err)
	}

	analyticsCfg, err := analytics.Load()
	if err != nil {
		return nil, err
	}
	analyticsMod, err := analyticsmodule.New(
		analyticsCfg,
		i.deps("analytics", authenticator),
		analyticsmodule.Ports{
			Users: userscontract.Resilient(usersMod.Port(), i.port("analytics", "users")),
			Video: videocontract.Resilient(videoMod.Port(), i.port("analytics", "video")),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("analytics: %w", err)
	}

	playlistsCfg, err := playlists.Load()
	if err != nil {
		return nil, err
	}
	playlistsMod, err := playlistsmodule.New(
		playlistsCfg,
		i.deps("playlists", authenticator),
		playlistsmodule.Ports{
			Users: userscontract.Resilient(usersMod.Port(), i.port("playlists", "users")),
			Video: videocontract.Resilient(videoMod.Port(), i.port("playlists", "video")),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("playlists: %w", err)
	}

	searchCfg, err := search.Load()
	if err != nil {
		return nil, err
	}
	searchMod, err := searchmodule.New(
		searchCfg,
		i.deps("search", authenticator),
		searchmodule.Ports{
			Users: userscontract.Resilient(usersMod.Port(), i.port("search", "users")),
			Video: videocontract.Resilient(videoMod.Port(), i.port("search", "video")),
			Playlists: playlistscontract.Resilient(
				playlistsMod.Port(),
				i.port("search", "playlists"),
			),
			Engagement: engagementcontract.Resilient(
				engagementMod.Port(),
				i.port("search", "engagement"),
			),
			Recommendations: recommendationscontract.Resilient(
				recommendationsMod.Port(),
				i.port("search", "recommendations"),
			),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}

	return []platform.Module{
		authMod,
		usersMod,
		transcodeMod,
		videoMod,
		playbackMod,
		engagementMod,
		commentsMod,
		recommendationsMod,
		feedMod,
		notificationsMod,
		analyticsMod,
		playlistsMod,
		searchMod,
	}, nil
}

// port returns the resilience policy for consumer's calls to the named
// provider. Each consumer gets its own breaker per provider, as each gRPC
// client would, and records it as the consumer.
func (i infra) port(consumer, provider string) *resilience.Policy {
	return resilience.New(provider, resilience.Options{
		MeterProvider: i.providers(consumer).Meter,
	})
}
