package main

import (
	"os"
	"path/filepath"

	c "github.com/TwiN/go-color"
)

var (
	// setupLeftovers match what an install that was cut short leaves behind, each up to the size of a whole client
	setupLeftovers = []string{"Versions/.setup-archive-*", "Versions/version-*.tmp-*"}

	// studioLeftovers match the files made for Studio gameservers. They hold a server ticket and a copy of a place, which may be private
	studioLeftovers = []string{
		"Versions/version-*/content/studio-serve-*.lua",
		"Versions/version-*/content/studio-map-*.rbxl",
	}
)

// removeLeftovers removes the temporary files of an Orbiter that was killed before it could. Nothing may be using files of the kind it's given
func removeLeftovers(patterns []string) {
	for _, pattern := range patterns {
		// the only possible error is a malformed pattern
		paths, _ := filepath.Glob(pattern)

		for _, path := range paths {
			if err := os.RemoveAll(path); err != nil {
				Log(c.InRed("Failed to remove a leftover file: " + err.Error()))
				continue
			}

			Log(c.InYellow("Removed leftover " + path))
		}
	}
}
