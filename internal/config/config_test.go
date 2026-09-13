package config

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDisplayNameIsSeparateFromIdentity(t *testing.T) {
	cfg, err := Load(write(t, `
storage_dir = "/tmp/x"
[[camera]]
name = "front"
display_name = "Front drive"
host = "10.0.0.1"
[[camera]]
name = "side"
host = "10.0.0.2"
`))
	if err != nil {
		t.Fatal(err)
	}
	// the identity is untouched by the label
	if cfg.Cameras[0].Name != "front" || cfg.Cameras[0].DisplayName != "Front drive" {
		t.Errorf("camera 0: name=%q display=%q", cfg.Cameras[0].Name, cfg.Cameras[0].DisplayName)
	}
	// without a label, the identity is shown as-is
	if cfg.Cameras[1].DisplayName != "side" {
		t.Errorf("camera 1 display %q, want it to fall back to the name", cfg.Cameras[1].DisplayName)
	}
	// storage and API paths must key on the identity, never the label
	if cfg.Cameras[0].Name == cfg.Cameras[0].DisplayName {
		t.Error("this fixture should have a label that differs from the identity")
	}
}

func TestDisplayNameMayBeAnything(t *testing.T) {
	// labels are free text: spaces, capitals, punctuation
	cfg, err := Load(write(t, `
[[camera]]
name = "cam1"
display_name = "Back Yard (east) - 4K"
host = "10.0.0.1"
`))
	if err != nil {
		t.Fatalf("a free-text display name was rejected: %v", err)
	}
	if cfg.Cameras[0].DisplayName != "Back Yard (east) - 4K" {
		t.Errorf("display name mangled: %q", cfg.Cameras[0].DisplayName)
	}
}

func TestIdentityIsStillValidated(t *testing.T) {
	// the identity ends up in paths and URLs, so it stays restricted
	for _, bad := range []string{"Front Drive", "../escape", "cam/1", ""} {
		if _, err := Load(write(t, "[[camera]]\nname = \""+bad+"\"\nhost = \"10.0.0.1\"\n")); err == nil {
			t.Errorf("name %q was accepted", bad)
		}
	}
}
