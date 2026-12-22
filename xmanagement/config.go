// Package xmanagement serves what a process shows its operators rather than its users -- the metrics, to begin with --
// on a port of its own.
package xmanagement

import (
	"fmt"

	"github.com/jupiter-eng/xone/xconfig"
)

// ConfigKey is this module's top-level key in the config file.
const ConfigKey = "XManagement"

// Config is the management port's configuration.
type Config struct {
	// Port is the port to listen on. Defaults to 0: there is no such port, and xgin / xecho / xbeego serve the metrics
	// at MetricPath on the application's.
	//
	// Set, it serves the metrics at /metrics, and MetricPath on the application's port is left to the application.
	Port int `yaml:"Port"`

	// Host is the address to listen on. Defaults to 0.0.0.0.
	//
	// The port has neither TLS nor authentication, so it must not be reachable from outside the internal network.
	Host string `yaml:"Host"`
}

// DefaultConfig holds every default in one place.
func DefaultConfig() Config { return Config{Host: "0.0.0.0"} }

// Validate checks what does not make sense in the configuration itself.
func (c Config) Validate() error {
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("Port must be 0-65535, got=%d", c.Port)
	}
	return nil
}

// Enabled reports whether the config file sets a management port, in which case a web framework leaves the metrics to
// it. Like any read of the configuration it may be called before xone.Run.
//
// An invalid block counts as not enabled: startup fails on it either way, with the error that names the field.
func Enabled() bool {
	c := DefaultConfig()
	return xconfig.Unmarshal(ConfigKey, &c) == nil && c.Port != 0
}
