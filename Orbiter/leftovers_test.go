package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveLeftovers(t *testing.T) {
	const version = "Versions/version-1.2.3"

	t.Chdir(t.TempDir())

	keep := []string{
		version + "/" + exeName,
		version + "/content/fonts.txt",
		version + "/content/studio-logo.png",
	}
	remove := []string{
		"Versions/.setup-archive-123",
		version + ".tmp-456/content/fonts.txt",
		version + "/content/studio-serve-1.lua",
		version + "/content/studio-map-2.rbxl",
	}

	for _, path := range append(keep, remove...) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removeLeftovers(setupLeftovers)
	removeLeftovers(studioLeftovers)

	for _, path := range keep {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s was removed: %v", path, err)
		}
	}

	for _, path := range remove {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s was left behind", path)
		}
	}

	if _, err := os.Stat(version + ".tmp-456"); !os.IsNotExist(err) {
		t.Error("the unfinished install directory was left behind")
	}
}
