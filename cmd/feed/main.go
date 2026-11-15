// Command feed runs the feed module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	feed [serve]   serve the module's API
//	feed migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/feed"
	feedmodule "github.com/franco-grobler/streamy-backend/internal/feed/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	engagementcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "feed",
		Migrations: feedmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := feed.Load()
			if err != nil {
				return nil, err
			}
			mod, err := feedmodule.New(cfg, rt.Deps(), feedmodule.Ports{
				Recommendations: recommendationscontract.Resilient(
					recommendationscontract.NewClient(rt.Conn("recommendations")),
					rt.Policy("recommendations"),
				),
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
				),
				Users: userscontract.Resilient(
					userscontract.NewClient(rt.Conn("users")),
					rt.Policy("users"),
				),
				Engagement: engagementcontract.Resilient(
					engagementcontract.NewClient(rt.Conn("engagement")),
					rt.Policy("engagement"),
				),
				Comments: commentscontract.Resilient(
					commentscontract.NewClient(rt.Conn("comments")),
					rt.Policy("comments"),
				),
			})
			if err != nil {
				return nil, err
			}
			return mod, nil
		},
	})
}
