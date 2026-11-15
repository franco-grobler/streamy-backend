// Command auth runs the auth module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	auth [serve]   serve the module's API and its port
//	auth migrate   apply the module's migrations to its database, then exit
//
// auth verifies tokens with the keys it signs with, as in the monolith, so it
// is the one service that does not fetch the published key set.
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/auth"
	authmodule "github.com/franco-grobler/streamy-backend/internal/auth/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	authcontract "github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "auth",
		Migrations: authmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg := auth.GetConfig()
			mod, err := authmodule.New(cfg, rt.DepsWithoutAuth())
			if err != nil {
				return nil, err
			}
			authcontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
