package auth

import (
	"fmt"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/config"
	"github.com/spf13/viper"
)

type authConfig struct {
	Jwt struct {
		SecretsDirectory string
		Lifetime         struct {
			Access  uint16
			Refresh uint16
		}
	}
}

// AuthConfigInstance viper instance for the auth module configuration.
var (
	AuthConfigInstance *viper.Viper
	Config             authConfig
)

func init() {
	AuthConfigInstance = config.New("auth")

	err := AuthConfigInstance.Unmarshal(&Config)
	if err != nil {
		panic(fmt.Sprintf("loading auth config failed %v", err))
	}
}
