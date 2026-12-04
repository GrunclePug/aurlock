package store

import (
	"bufio"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"strings"
)

// Config holds optional user settings from ~/.config/aurlock/config.
type Config struct {
	AICmds []string
}

// LoadConfig reads a plain key = value config file. Missing files return an
// empty Config with nil error. Unknown keys invoke warn and are ignored so
// older binaries stay compatible with newer dotfiles.
func LoadConfig(path string, warn func(string, ...any)) (Config, error) {
	var cfg Config
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for i := 1; sc.Scan(); i++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			if warn != nil {
				warn("config:%d: ignoring malformed line (missing '=')", i)
			}
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "ai_cmd":
			if val != "" {
				cfg.AICmds = append(cfg.AICmds, val)
			}
		default:
			if warn != nil {
				warn("config:%d: unknown key %q (ignored)", i, key)
			}
		}
	}
	return cfg, sc.Err()
}
