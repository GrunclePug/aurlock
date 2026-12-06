package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config holds optional user settings from ~/.config/aurlock/config.toml.
type Config struct {
	AICmds []string `toml:"ai_cmds"`
}

// LoadConfig reads and strictly validates aurlock's TOML config file.
// Missing files return defaults with nil error. If config.toml does not exist
// and a legacy sibling "config" file is present, warn is invoked with a
// migration notice and defaults are returned.
func LoadConfig(path string, warn func(string, ...any)) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if warn != nil && filepath.Base(path) == "config.toml" {
			legacy := filepath.Join(filepath.Dir(path), "config")
			if fi, lerr := os.Stat(legacy); lerr == nil && !fi.IsDir() {
				warn("warning: ignoring legacy config %s; migrate to %s (e.g. ai_cmds = [...])", legacy, path)
			}
		}
		return cfg, nil
	}
	if err != nil {
		return Config{}, fmt.Errorf("read %s: %w", path, err)
	}
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", path, err)
	}
	var unknown []string
	seen := map[string]bool{}
	addUnknown := func(k toml.Key) {
		s := k.String()
		if !seen[s] {
			seen[s] = true
			unknown = append(unknown, s)
		}
	}
	for _, k := range md.Undecoded() {
		addUnknown(k)
	}
	// BurntSushi/toml matches struct tags case-insensitively, so also check
	// exact key spelling to reject variants like AI_CMDS.
	for _, k := range md.Keys() {
		if k.String() != "ai_cmds" {
			addUnknown(k)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return Config{}, fmt.Errorf("%s: unknown config key(s): %s", path, strings.Join(unknown, ", "))
	}
	for i, cmd := range cfg.AICmds {
		if strings.ContainsRune(cmd, '\x00') {
			return Config{}, fmt.Errorf("%s: ai_cmds[%d] contains NUL byte", path, i)
		}
		trimmed := strings.TrimSpace(cmd)
		if trimmed == "" {
			return Config{}, fmt.Errorf("%s: ai_cmds[%d] must not be empty", path, i)
		}
		cfg.AICmds[i] = trimmed
	}
	return cfg, nil
}
