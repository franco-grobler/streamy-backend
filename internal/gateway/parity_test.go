package gateway_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	analyticsapi "github.com/franco-grobler/streamy-backend/internal/analytics/api"
	authapi "github.com/franco-grobler/streamy-backend/internal/auth/api"
	commentsapi "github.com/franco-grobler/streamy-backend/internal/comments/api"
	engagementapi "github.com/franco-grobler/streamy-backend/internal/engagement/api"
	feedapi "github.com/franco-grobler/streamy-backend/internal/feed/api"
	"github.com/franco-grobler/streamy-backend/internal/gateway"
	notificationsapi "github.com/franco-grobler/streamy-backend/internal/notifications/api"
	playbackapi "github.com/franco-grobler/streamy-backend/internal/playback/api"
	playlistsapi "github.com/franco-grobler/streamy-backend/internal/playlists/api"
	recommendationsapi "github.com/franco-grobler/streamy-backend/internal/recommendations/api"
	searchapi "github.com/franco-grobler/streamy-backend/internal/search/api"
	transcodeapi "github.com/franco-grobler/streamy-backend/internal/transcode/api"
	usersapi "github.com/franco-grobler/streamy-backend/internal/users/api"
	videoapi "github.com/franco-grobler/streamy-backend/internal/video/api"
)

// registrations are how each module puts its routes on a mux, exactly as its
// platform.Module does in either build. playback mounts a list of its own
// rather than calling its generated Register.
var registrations = map[string]func(*http.ServeMux){
	"analytics":       func(mux *http.ServeMux) { analyticsapi.Register(mux, nil, nil) },
	"auth":            func(mux *http.ServeMux) { authapi.Register(mux, nil, nil) },
	"comments":        func(mux *http.ServeMux) { commentsapi.Register(mux, nil, nil) },
	"engagement":      func(mux *http.ServeMux) { engagementapi.Register(mux, nil, nil) },
	"feed":            func(mux *http.ServeMux) { feedapi.Register(mux, nil, nil) },
	"notifications":   func(mux *http.ServeMux) { notificationsapi.Register(mux, nil, nil) },
	"playback":        func(mux *http.ServeMux) { playbackapi.Mount(mux, nil, nil) },
	"playlists":       func(mux *http.ServeMux) { playlistsapi.Register(mux, nil, nil) },
	"recommendations": func(mux *http.ServeMux) { recommendationsapi.Register(mux, nil, nil) },
	"search":          func(mux *http.ServeMux) { searchapi.Register(mux, nil, nil) },
	"transcode":       func(mux *http.ServeMux) { transcodeapi.Register(mux, nil, nil) },
	"users":           func(mux *http.ServeMux) { usersapi.Register(mux, nil, nil) },
	"video":           func(mux *http.ServeMux) { videoapi.Register(mux, nil, nil) },
}

// Every route in the gateway's table must be one its module really serves,
// under the same pattern: the table is generated from the generated
// servers, and this holds it to what the modules register, playback's
// hand-written list included.
func TestEveryRouteIsOneItsModuleServes(t *testing.T) {
	muxes := map[string]*http.ServeMux{}
	for module, register := range registrations {
		mux := http.NewServeMux()
		register(mux)
		muxes[module] = mux
	}

	for _, r := range gateway.Routes {
		mux, ok := muxes[r.Module]
		require.True(t, ok, "no registration for %s", r.Module)

		method, path := concrete(r.Pattern)
		_, pattern := mux.Handler(httptest.NewRequest(method, path, nil))

		assert.Equal(t, r.Pattern, pattern, "%s on %s", r.Pattern, r.Module)
	}
	assert.Len(t, registrations, len(muxes))
}
