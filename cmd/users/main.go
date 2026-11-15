// Command users runs the users module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	users [serve]   serve the module's API and its port
//	users migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/service"
	"github.com/franco-grobler/streamy-backend/internal/users"
	usersmodule "github.com/franco-grobler/streamy-backend/internal/users/module"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	userscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "users",
		Migrations: usersmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg := users.GetConfig()
			mod, err := usersmodule.New(cfg, rt.Deps(), usersmodule.Ports{
				Auth: authcontract.Resilient(
					authcontract.NewClient(rt.Conn("auth")),
					rt.Policy("auth"),
				),
			})
			if err != nil {
				return nil, err
			}
			userscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
