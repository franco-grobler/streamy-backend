// Command search runs the search module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	search [serve]   serve the module's API and its port
//	search migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/search"
	searchmodule "github.com/franco-grobler/streamy-backend/internal/search/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	searchcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/search"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "search",
		Migrations: searchmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := search.Load()
			if err != nil {
				return nil, err
			}
			mod, err := searchmodule.New(cfg, rt.Deps(), searchmodule.Ports{
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
				),
				Playlists: playlistscontract.Resilient(
					playlistscontract.NewClient(rt.Conn("playlists")),
					rt.Policy("playlists"),
				),
				Engagement: engagementcontract.Resilient(
					engagementcontract.NewClient(rt.Conn("engagement")),
					rt.Policy("engagement"),
				),
				Recommendations: recommendationscontract.Resilient(
					recommendationscontract.NewClient(rt.Conn("recommendations")),
					rt.Policy("recommendations"),
				),
			})
			if err != nil {
				return nil, err
			}
			searchcontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
