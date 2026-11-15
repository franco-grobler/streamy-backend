// Command engagement runs the engagement module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	engagement [serve]   serve the module's API and its port
//	engagement migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/engagement"
	engagementmodule "github.com/franco-grobler/streamy-backend/internal/engagement/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "engagement",
		Migrations: engagementmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg := engagement.GetConfig()
			mod, err := engagementmodule.New(cfg, rt.Deps(), engagementmodule.Ports{
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
				),
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
			})
			if err != nil {
				return nil, err
			}
			engagementcontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
