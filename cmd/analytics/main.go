// Command analytics runs the analytics module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	analytics [serve]   serve the module's API and its port
//	analytics migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/analytics"
	analyticsmodule "github.com/franco-grobler/streamy-backend/internal/analytics/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	analyticscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "analytics",
		Migrations: analyticsmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := analytics.Load()
			if err != nil {
				return nil, err
			}
			mod, err := analyticsmodule.New(cfg, rt.Deps(), analyticsmodule.Ports{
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
			analyticscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
