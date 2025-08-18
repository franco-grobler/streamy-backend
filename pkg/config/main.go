package config

import (
	"strings"

	"github.com/spf13/viper"
)

// New Creates a new viper instance for the specified module.
// Set the config file path to "config" directory, the config file
// name to the module name. Must use yaml format.
// Environment variables are prefixed with "STREAMY_" followed by the
// module name in uppercase.
func New(module string) *viper.Viper {
	config := viper.New()
	config.SetConfigFile("./config/" + module + ".yaml")

	prefix := "STREAMY_" + strings.ToUpper(module) + "_"
	config.SetEnvPrefix(prefix)

	if err := config.ReadInConfig(); err != nil {
		panic("loading config failed: " + err.Error())
	}

	config.AutomaticEnv()

	return config
}
