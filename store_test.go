package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoreAddReloadAndDelete(t *testing.T) {
	dir := t.TempDir()

	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	app1, err := store.Add(App{
		Name:          "Jellyfin",
		ContainerName: "jellyfin",
		StartCmd:      []string{"docker", "compose", "-f", "/srv/jellyfin/docker-compose.yml", "up", "-d"},
		StopCmd:       []string{"docker", "compose", "-f", "/srv/jellyfin/docker-compose.yml", "stop"},
	})
	if err != nil {
		t.Fatalf("Add app1 failed: %v", err)
	}
	if app1.ID != "jellyfin" {
		t.Fatalf("expected id 'jellyfin', got %q", app1.ID)
	}

	// Second app with same name gets unique slug.
	app2, err := store.Add(App{
		Name:     "Jellyfin",
		StartCmd: []string{"docker", "start", "jellyfin-test"},
		StopCmd:  []string{"docker", "stop", "jellyfin-test"},
	})
	if err != nil {
		t.Fatalf("Add app2 failed: %v", err)
	}
	if app2.ID != "jellyfin-2" {
		t.Fatalf("expected id 'jellyfin-2', got %q", app2.ID)
	}

	// Reload from disk.
	reloaded, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reload NewStore failed: %v", err)
	}
	list := reloaded.List()
	if len(list) != 2 {
		t.Fatalf("expected 2 apps after reload, got %d", len(list))
	}

	// Save a logo for app1 and verify cleanup on delete.
	logoName, err := reloaded.SaveLogo(app1.ID, "icon.png", bytes.NewReader([]byte("fake-png-bytes")))
	if err != nil {
		t.Fatalf("SaveLogo failed: %v", err)
	}
	if err := reloaded.UpdateLogo(app1.ID, logoName); err != nil {
		t.Fatalf("UpdateLogo failed: %v", err)
	}

	logoPath := filepath.Join(reloaded.LogosDir(), logoName)
	if _, err := os.Stat(logoPath); err != nil {
		t.Fatalf("expected logo file at %s: %v", logoPath, err)
	}

	if _, err := reloaded.Delete(app1.ID); err != nil {
		t.Fatalf("Delete app1 failed: %v", err)
	}
	if _, err := os.Stat(logoPath); !os.IsNotExist(err) {
		t.Fatalf("expected unreferenced logo file to be deleted, stat err=%v", err)
	}
}

func TestStoreValidationAndPathTraversal(t *testing.T) {
	dir := t.TempDir()
	store, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}

	if _, err := store.Add(App{
		Name:     "Bad",
		StartCmd: []string{},
		StopCmd:  []string{"docker", "stop", "bad"},
	}); err == nil {
		t.Fatal("expected error for empty start_cmd")
	}

	badPaths := []string{
		"",
		".",
		"..",
		"../apps.json",
		"sub/file.png",
		`..\apps.json`,
		"/etc/passwd",
	}
	for _, p := range badPaths {
		if _, err := store.ResolveLogoPath(p); err == nil {
			t.Errorf("expected ResolveLogoPath(%q) to fail", p)
		}
	}

	valid, err := store.ResolveLogoPath("jellyfin.png")
	if err != nil {
		t.Fatalf("expected valid logo path, got err: %v", err)
	}
	if !strings.HasPrefix(valid, store.LogosDir()+string(filepath.Separator)) {
		t.Fatalf("resolved path %q escaped logos dir %q", valid, store.LogosDir())
	}
}
