// Command playlists runs the playlists module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	playlists [serve]   serve the module's API and its port
//	playlists migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/playlists"
	playlistsmodule "github.com/franco-grobler/streamy-backend/internal/playlists/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	playlistscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "playlists",
		Migrations: playlistsmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := playlists.Load()
			if err != nil {
				return nil, err
			}
			mod, err := playlistsmodule.New(cfg, rt.Deps(), playlistsmodule.Ports{
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
				),
			})
			if err != nil {
				return nil, err
			}
			playlistscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
