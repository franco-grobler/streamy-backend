// Command notifications runs the notifications module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	notifications [serve]   serve the module's API and its port
//	notifications migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/notifications"
	notificationsmodule "github.com/franco-grobler/streamy-backend/internal/notifications/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	notificationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "notifications",
		Migrations: notificationsmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := notifications.Load()
			if err != nil {
				return nil, err
			}
			mod, err := notificationsmodule.New(cfg, rt.Deps(), notificationsmodule.Ports{
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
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
			notificationscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
