// Command video runs the video module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	video [serve]   serve the module's API and its port
//	video migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/service"
	"github.com/franco-grobler/streamy-backend/internal/video"
	videomodule "github.com/franco-grobler/streamy-backend/internal/video/module"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "video",
		Migrations: videomodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := video.Load()
			if err != nil {
				return nil, err
			}
			mod, err := videomodule.New(cfg, rt.Deps(), videomodule.Ports{
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
				Transcode: transcodecontract.Resilient(
					transcodecontract.NewClient(rt.Conn("transcode")),
					rt.Policy("transcode"),
				),
			})
			if err != nil {
				return nil, err
			}
			videocontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
