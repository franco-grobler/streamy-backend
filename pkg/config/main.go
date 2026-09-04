package config

import (
	"strings"

	"github.com/spf13/viper"
)

// New Creates a new viper instance for the specified module.
// Set the config file path to "config" directory, the config file
// name to the module name. Must use yaml format.
// Environment variables are prefixed with "STREAMY_" followed by the
// module name in uppercase, so the auth module's "database.host" key is
// overridden by STREAMY_AUTH_DATABASE_HOST.
func New(module string) *viper.Viper {
	config := viper.New()
	config.SetConfigFile("./config/" + module + ".yaml")

	// Viper joins the prefix and the key with an underscore of its own, so the
	// prefix must not carry a trailing one.
	config.SetEnvPrefix("STREAMY_" + strings.ToUpper(module))
	// Nested keys are separated by a dot, environment variables by an
	// underscore.
	config.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	if err := config.ReadInConfig(); err != nil {
		panic("loading config failed: " + err.Error())
	}

	config.AutomaticEnv()

	return config
}
