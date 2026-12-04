package store

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	// Missing file returns empty config without error.
	cfg, err := LoadConfig(filepath.Join(dir, "missing"), nil)
	if err != nil || len(cfg.AICmds) != 0 {
		t.Fatalf("missing config: cfg=%+v err=%v", cfg, err)
	}

	p := filepath.Join(dir, "config")
	body := `
# comment line
ai_cmd = agy -p --model neon
unknown_future_key = hello
ai_cmd = claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model opus
malformed line without equals
`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	var warns []string
	cfg, err = LoadConfig(p, func(f string, args ...any) {
		warns = append(warns, fmt.Sprintf(f, args...))
	})
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	want := []string{
		"agy -p --model neon",
		`claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model opus`,
	}
	if !slices.Equal(cfg.AICmds, want) {
		t.Fatalf("AICmds = %q, want %q", cfg.AICmds, want)
	}
	if len(warns) != 2 {
		t.Fatalf("expected 2 warnings (unknown key + malformed line), got %q", warns)
	}
}
