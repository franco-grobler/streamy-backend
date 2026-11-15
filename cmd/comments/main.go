// Command comments runs the comments module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	comments [serve]   serve the module's API and its port
//	comments migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/comments"
	commentsmodule "github.com/franco-grobler/streamy-backend/internal/comments/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	commentscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "comments",
		Migrations: commentsmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg := comments.GetConfig()
			mod, err := commentsmodule.New(cfg, rt.Deps(), commentsmodule.Ports{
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
			commentscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
