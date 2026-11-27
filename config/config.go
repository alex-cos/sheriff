package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// minGracePeriod is the shortest time given to services to stop gracefully.
const minGracePeriod = 5 * time.Second

// Config represents the top-level application configuration loaded from a YAML file.
type Config struct {
	StopTimeout time.Duration   `yaml:"stopTimeout"`
	LogLevel    string          `yaml:"logLevel"`
	Monitor     MonitorConfig   `yaml:"monitor"`
	Services    []ServiceConfig `yaml:"services"`
}

// MonitorConfig holds settings for the periodic service monitor.
type MonitorConfig struct {
	Period  time.Duration `yaml:"period"`
	Restart bool          `yaml:"restart"`
}

// ServiceConfig defines a single managed service with its command, arguments,
// dependencies, restart policy, and retry count.
type ServiceConfig struct {
	Name        string   `yaml:"name"`
	Command     string   `yaml:"command"`
	Argument    []string `yaml:"arguments"`
	DependsOn   []string `yaml:"dependsOn"`
	MaxRetries  int      `yaml:"maxRetries"`
	RestartDeps bool     `yaml:"restartDeps"`
}

// Load reads a YAML file, decodes it into the Config struct, and runs
// validation. Unknown keys are rejected.
func (c *Config) Load(filename string) error {
	yamlFile, err := os.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read configuration file '%s': %w", filename, err)
	}

	decoder := yaml.NewDecoder(bytes.NewReader(yamlFile))
	decoder.KnownFields(true)

	// io.EOF means the file is empty, which is left to the validation.
	err = decoder.Decode(c)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("failed to decode configuration file '%s': %w", filename, err)
	}

	return c.Validate()
}

// GracePeriod returns the time given to services to stop gracefully before
// being killed: StopTimeout, but never less than 5 seconds.
func (c *Config) GracePeriod() time.Duration {
	return max(c.StopTimeout, minGracePeriod)
}

// Validate checks that the configuration is consistent: at least one service,
// valid log level, non-negative timeouts, unique non-empty service names,
// every service has a command, and dependencies refer to declared services.
func (c *Config) Validate() error {
	if len(c.Services) == 0 {
		return errors.New("configuration must define at least one service")
	}

	if c.StopTimeout < 0 {
		return errors.New("stopTimeout must be non-negative")
	}

	if c.Monitor.Period < 0 {
		return errors.New("monitor.period must be non-negative")
	}

	switch c.LogLevel {
	case "debug", "info", "warn", "error", "":
	default:
		return fmt.Errorf("invalid logLevel '%s': must be debug, info, warn, or error", c.LogLevel)
	}

	names := make(map[string]bool, len(c.Services))
	for _, s := range c.Services {
		if s.Name == "" {
			return errors.New("each service must have a non-empty name")
		}
		if names[s.Name] {
			return fmt.Errorf("duplicate service name '%s'", s.Name)
		}
		names[s.Name] = true

		if s.Command == "" {
			return fmt.Errorf("service '%s': command is required", s.Name)
		}
	}

	// All the names must be known first: a service may depend on a later one.
	return c.validateDependencies(names)
}

// validateDependencies checks that each service only depends on declared
// services, and lists each of them once.
func (c *Config) validateDependencies(names map[string]bool) error {
	for _, s := range c.Services {
		seen := make(map[string]bool, len(s.DependsOn))
		for _, dep := range s.DependsOn {
			if !names[dep] {
				return fmt.Errorf("service '%s': unknown dependency '%s'", s.Name, dep)
			}
			if seen[dep] {
				return fmt.Errorf("service '%s': duplicate dependency '%s'", s.Name, dep)
			}
			seen[dep] = true
		}
	}

	return nil
}
