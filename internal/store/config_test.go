package store

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")

	// Missing config.toml returns defaults with no error and no warnings.
	var warns []string
	warn := func(f string, args ...any) {
		warns = append(warns, fmt.Sprintf(f, args...))
	}
	cfg, err := LoadConfig(cfgPath, warn)
	if err != nil || len(cfg.AICmds) != 0 || len(warns) != 0 {
		t.Fatalf("missing config: cfg=%+v warns=%q err=%v", cfg, warns, err)
	}

	// Legacy sibling "config" file without config.toml warns clearly and uses defaults.
	legacyPath := filepath.Join(dir, "config")
	if err := os.WriteFile(legacyPath, []byte("ai_cmd = claude -p\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig(cfgPath, warn)
	if err != nil || len(cfg.AICmds) != 0 {
		t.Fatalf("legacy config fallback: cfg=%+v err=%v", cfg, err)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "legacy config") || !strings.Contains(warns[0], cfgPath) {
		t.Fatalf("expected 1 legacy migration warning, got %q", warns)
	}

	// Valid config.toml loads ordered ai_cmds and suppresses legacy warning.
	body := `
# ordered AI reviewer commands
ai_cmds = [
  'agy -p --model neon',
  'claude -p --tools "" --safe-mode --strict-mcp-config --no-session-persistence --model opus',
]
`
	if err := os.WriteFile(cfgPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	warns = nil
	cfg, err = LoadConfig(cfgPath, warn)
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
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings when config.toml exists: %q", warns)
	}
}

func TestLoadConfigErrors(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantParts []string
	}{
		{
			name:      "unknown top-level keys",
			body:      "ai_cmds = ['claude -p']\nzebra = 1\nalpha = 'hello'\n",
			wantParts: []string{"unknown config key(s)", "alpha", "zebra"},
		},
		{
			name:      "unknown nested table key",
			body:      "[extra]\nfoo = true\n",
			wantParts: []string{"unknown config key(s)", "extra", "extra.foo"},
		},
		{
			name:      "legacy singular key rejected",
			body:      "ai_cmd = 'claude -p'\n",
			wantParts: []string{"unknown config key(s)", "ai_cmd"},
		},
		{
			name:      "case-variant key rejected",
			body:      "AI_CMDS = ['claude -p']\n",
			wantParts: []string{"unknown config key(s)", "AI_CMDS"},
		},
		{
			name:      "duplicate case-variant key rejected",
			body:      "ai_cmds = ['claude -p']\nAI_CMDS = ['other']\n",
			wantParts: []string{"unknown config key(s)", "AI_CMDS"},
		},
		{
			name:      "malformed TOML syntax",
			body:      "ai_cmds = not valid toml\n",
			wantParts: []string{"parse"},
		},
		{
			name:      "wrong type for ai_cmds",
			body:      "ai_cmds = 'claude -p'\n",
			wantParts: []string{"parse"},
		},
		{
			name:      "empty command entry",
			body:      "ai_cmds = ['claude -p', '   ']\n",
			wantParts: []string{"ai_cmds[1]", "must not be empty"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := LoadConfig(p, nil)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("error %q lacks %q", err.Error(), part)
				}
			}
		})
	}
}
