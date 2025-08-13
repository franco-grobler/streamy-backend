package auth

import (
	"fmt"

	"github.com/Franco-from-Owlish/streamy/pkg/config"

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

var (
	AuthConfigInstance *viper.Viper
	Config             authConfig
)

// init Creates a new viper instance for the auth module and loads the configuration.
func init() {
	AuthConfigInstance = config.New("auth")
	err := AuthConfigInstance.Unmarshal(&Config)
	if err != nil {
		panic(fmt.Sprintf("loading auth config failed %v", err))
	}
}
