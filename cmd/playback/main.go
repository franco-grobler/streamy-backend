// Command playback runs the playback module as a service of its own, in the
// micro-services build. See internal/service.
//
// Usage:
//
//	playback [serve]   serve the module's API
//	playback migrate   apply the module's migrations to its database, then exit
package main

import (
	"github.com/franco-grobler/streamy-backend/internal/playback"
	playbackmodule "github.com/franco-grobler/streamy-backend/internal/playback/module"
	"github.com/franco-grobler/streamy-backend/internal/service"
	transcodecontract "github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	videocontract "github.com/franco-grobler/streamy-backend/pkg/contracts/video"
	"github.com/franco-grobler/streamy-backend/pkg/platform"
)

func main() {
	service.Main(service.Spec{
		Name:       "playback",
		Migrations: playbackmodule.Migrations,
		Build: func(rt *service.Runtime) (platform.Module, error) {
			cfg, err := playback.Load()
			if err != nil {
				return nil, err
			}
			mod, err := playbackmodule.New(cfg, rt.Deps(), playbackmodule.Ports{
				Video: videocontract.Resilient(
					videocontract.NewClient(rt.Conn("video")),
					rt.Policy("video"),
				),
				Transcode: transcodecontract.Resilient(
					transcodecontract.NewClient(rt.Conn("transcode")),
					rt.Policy("transcode"),
				),
			})
			if err != nil {
				return nil, err
			}
			return mod, nil
		},
	})
}
