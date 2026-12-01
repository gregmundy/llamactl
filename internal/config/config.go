package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Config is the on-disk representation of ~/.config/llamactl/config.yaml.
// Fields are camel-cased in YAML to match `llamactl config <key>` argument
// names. Zero values mean "unset, fall back to defaults".
type Config struct {
	LlamaServerPath string `yaml:"llama_server_path"`
	DefaultPort     int    `yaml:"default_port"`
	ModelsDir       string `yaml:"models_dir"`
	HFToken         string `yaml:"hf_token"`
	LogLevel        string `yaml:"log_level"`
	APIKey          string `yaml:"api_key"`

	// BindHost is the address llama-server listens on for `serve`
	// (llama-server's --host: an IP, "localhost", or a comma-separated
	// list). Empty means 0.0.0.0. The --host flag on serve overrides it.
	BindHost string `yaml:"bind_host,omitempty"`

	// Telemetry sidecar (llamactl-telemetryd) configuration. Defaults
	// applied at use time when zero: port=18080, host=0.0.0.0,
	// interval=2s. Interval is stored as a string so YAML stays
	// human-readable; parsed via time.ParseDuration on use.
	TelemetryPort     int    `yaml:"telemetry_port"`
	TelemetryHost     string `yaml:"telemetry_host"`
	TelemetryInterval string `yaml:"telemetry_interval"`

	// MemoryReserveGiB is the OS-headroom reserve subtracted from physical
	// RAM when computing the memory budget for the serve and fit gates.
	// Default applied at call site: 6 GiB. Zero means "use the default."
	// Range [0, 64]; out-of-range values are clamped at config load.
	MemoryReserveGiB int `yaml:"memory_reserve_gib,omitempty"`

	// StorageHeadroomGiB is the GiB of disk space the add gate leaves free
	// after a download. Default applied at call site: 1 GiB. Zero means
	// "use the default." Range [0, 64]; out-of-range values are clamped
	// at config load.
	StorageHeadroomGiB int `yaml:"storage_headroom_gib,omitempty"`
}

// Load reads path and returns the parsed Config. A missing file is not an
// error — Load returns the zero Config. Malformed YAML is.
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	// Clamp the safety-gate knobs to [0, 64] so a hand-edited config
	// can't break the gate. The cobra "config set" path already validates,
	// but direct edits to ~/.config/llamactl/config.yaml bypass it.
	if cfg.MemoryReserveGiB < 0 {
		cfg.MemoryReserveGiB = 0
	} else if cfg.MemoryReserveGiB > 64 {
		cfg.MemoryReserveGiB = 64
	}
	if cfg.StorageHeadroomGiB < 0 {
		cfg.StorageHeadroomGiB = 0
	} else if cfg.StorageHeadroomGiB > 64 {
		cfg.StorageHeadroomGiB = 64
	}
	return cfg, nil
}

// Save marshals cfg to YAML and atomically writes it to path. The parent
// directory is created (mode 0o755) if it does not exist. The file is written
// to a sibling .tmp file first and then renamed so that readers never see a
// partially written file. The file mode is 0o600 because the config may
// contain tokens (HFToken, APIKey).
func Save(path string, cfg Config) error {
	b, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create config dir %s: %w", dir, err)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return fmt.Errorf("write temp config %s: %w", tmp, err)
	}

	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp config to %s: %w", path, err)
	}

	return nil
}
