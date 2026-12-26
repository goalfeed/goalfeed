package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/spf13/viper"
)

// mu guards the global viper instance. viper is not safe for concurrent use,
// and Goalfeed reads config from many goroutines (pollers, Home Assistant
// sends, the app log) while the web API can change it at runtime. Every
// access to the global viper outside this package's init must go through the
// helpers below. Nothing is called back while mu is held.
var mu sync.RWMutex

func init() {
	mu.Lock()
	defer mu.Unlock()
	// Set the file name of the configurations file
	viper.SetConfigName("config")
	viper.SetConfigType("yaml") // Type of the config file
	// Set the path to look for the configurations file
	viper.AddConfigPath(".")

	// Enable environment variable overriding
	viper.AutomaticEnv()

	// Read in the configuration file
	viper.SetEnvPrefix("GOALFEED")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	// Defaults
	viper.SetDefault("nfl.fastcast.enabled", true)
	// NFL Fastcast keepalive/reconnect defaults
	viper.SetDefault("nfl.fastcast.ping_interval_sec", 20)
	viper.SetDefault("nfl.fastcast.pong_wait_sec", 60)
	viper.SetDefault("nfl.fastcast.reconnect_base_ms", 2000)
	viper.SetDefault("nfl.fastcast.reconnect_max_ms", 30000)
	// Security defaults: reject remote (non-private) Home Assistant URLs and
	// don't let the runtime API persist config changes to disk unless the
	// operator opts in.
	viper.SetDefault("home_assistant.allow_remote_url", false)
	viper.SetDefault("web.allow_config_writes", false)
	// Seconds to hold back Home Assistant output to match a TV or stream.
	viper.SetDefault("home_assistant.broadcast_delay_seconds", 0)
	// IIHF game-center tournament ids to follow; 781 = World Juniors 2027.
	viper.SetDefault("iihf.tournament_ids", []string{"781"})
	if err := viper.ReadInConfig(); err != nil {
		var notFound viper.ConfigFileNotFoundError
		if errors.As(err, &notFound) {
			configMissing = true
		}
	}
}

// configMissing records whether startup found a config.yaml. Goalfeed can run
// without one (flags and GOALFEED_* env vars are enough), so this is not fatal
// — but a run with no config and no watched teams does nothing useful while
// still logging every scheduled game, which reads as a broken install rather
// than a missing file.
var configMissing bool

// MissingConfigNotice returns a one-line message to print at startup when no
// config.yaml was found AND no teams were configured by any other means, or ""
// when there is nothing to say. Callers print it once, before the log opens.
func MissingConfigNotice() string {
	if !configMissing {
		return ""
	}
	mu.RLock()
	defer mu.RUnlock()
	for _, k := range []string{
		"watch.nhl", "watch.mlb", "watch.cfl", "watch.nfl", "watch.iihf",
	} {
		if len(viper.GetStringSlice(k)) > 0 {
			return ""
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = "the current directory"
	}
	return fmt.Sprintf(
		"No config.yaml found in %s, and no teams set via flags or GOALFEED_* env vars, "+
			"so Goalfeed has nothing to watch. Create a config.yaml next to the binary "+
			"(see config.example.yaml in the release archive), or pass --nhl WPG to try it "+
			"right now. Full reference: https://goalfeed.ca/docs/configuration/",
		cwd,
	)
}

// Get a configuration value as string
func GetString(key string) string {
	mu.RLock()
	defer mu.RUnlock()
	return viper.GetString(key)
}

// GetStringSlice returns a configuration value as a string slice.
func GetStringSlice(key string) []string {
	mu.RLock()
	defer mu.RUnlock()
	return viper.GetStringSlice(key)
}

// GetBool returns a configuration value as a bool.
func GetBool(key string) bool {
	mu.RLock()
	defer mu.RUnlock()
	return viper.GetBool(key)
}

// GetFloat64 returns a configuration value as a float64.
func GetFloat64(key string) float64 {
	mu.RLock()
	defer mu.RUnlock()
	return viper.GetFloat64(key)
}

// GetInt returns a configuration value as an int.
func GetInt(key string) int {
	mu.RLock()
	defer mu.RUnlock()
	return viper.GetInt(key)
}

// Set overrides a configuration value for the running process.
func Set(key string, value interface{}) {
	mu.Lock()
	defer mu.Unlock()
	viper.Set(key, value)
}

// SetAll overrides several configuration values at once, so no reader sees
// some of them changed and others not (e.g. a Home Assistant URL with the
// previous URL's token).
func SetAll(values map[string]interface{}) {
	mu.Lock()
	defer mu.Unlock()
	for k, v := range values {
		viper.Set(k, v)
	}
}

// WriteConfig persists the current configuration to the config file in use.
func WriteConfig() error {
	mu.Lock()
	defer mu.Unlock()
	return viper.WriteConfig()
}

// SetConfigFile sets the config file used by WriteConfig/ReadInConfig.
func SetConfigFile(path string) {
	mu.Lock()
	defer mu.Unlock()
	viper.SetConfigFile(path)
}

// ReadInConfig (re)reads the config file. Use SetConfigFile or
// SetConfigNameAndPath first to choose which file.
func ReadInConfig() error {
	mu.Lock()
	defer mu.Unlock()
	return viper.ReadInConfig()
}

// SetConfigNameAndPath sets the config file name (without extension) and a
// directory to search for it. Intended for tests.
func SetConfigNameAndPath(name, path string) {
	mu.Lock()
	defer mu.Unlock()
	viper.SetConfigName(name)
	viper.AddConfigPath(path)
}

// EnableEnv turns on viper.AutomaticEnv with "." -> "_" key replacement.
// Intended for tests.
func EnableEnv() {
	mu.Lock()
	defer mu.Unlock()
	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
}

// Reset clears all configuration (viper.Reset). Intended for tests.
func Reset() {
	mu.Lock()
	defer mu.Unlock()
	viper.Reset()
}
