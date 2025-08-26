package auth

import (
	"sync"

	"github.com/spf13/viper"

	"github.com/Franco-from-Owlish/streamy-backend/pkg/config"
)

// Config contains the configuration for the auth module.
type Config struct {
	Jwt struct {
		Secrets struct {
			// Directory is the directory where the JWT keys are stored.
			Directory string
		}
		Lifetime struct {
			// Access is the lifetime of access tokens in seconds.
			Access uint16
			// Refresh is the lifetime of refresh tokens in seconds.
			Refresh uint16
		}
	}
}

// authConfigInstance viper instance for the auth module configuration.
var (
	authConfigInstance *viper.Viper
	loaded             Config
	once               sync.Once
)

// GetConfig get a single instance of the auth configuration.
func GetConfig() Config {
	once.Do(func() {
		authConfigInstance = config.New("auth")
		err := authConfigInstance.Unmarshal(&loaded)
		if err != nil {
			Logger.Error("Failed to load auth configuration", "error", err)
		}
	})

	return loaded
}
