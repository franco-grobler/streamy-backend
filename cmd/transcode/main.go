// Command transcode runs the transcode module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	transcode [serve]   serve the module's API and its port
//	transcode migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/service"
	"github.com/franco-grobler/streamy-backend/internal/transcode"
	transcodemodule "github.com/franco-grobler/streamy-backend/internal/transcode/module"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "transcode",
		Migrations: transcodemodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := transcode.Load()
			if err != nil {
				return nil, err
			}
			mod, err := transcodemodule.New(cfg, rt.Deps(), transcodemodule.Ports{})
			if err != nil {
				return nil, err
			}
			transcodecontract.Register(rt.GRPC(), mod.Port())

			return mod, nil
		},
	})
}
