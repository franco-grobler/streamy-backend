// Command recommendations runs the recommendations module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	recommendations [serve]   serve the module's API and its port
//	recommendations migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/recommendations"
	recommendationsmodule "github.com/franco-grobler/streamy-backend/internal/recommendations/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	recommendationscontract "github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "recommendations",
		Migrations: recommendationsmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := recommendations.Load()
			if err != nil {
				return nil, err
			}
			mod, err := recommendationsmodule.New(cfg, rt.Deps(), recommendationsmodule.Ports{})
			if err != nil {
				return nil, err
			}
			recommendationscontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
