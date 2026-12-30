package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// Installed Studio packages can retain verbose local flags even after the Site changes.
// Keep the other settings intact and replace the file only after a complete write.
func quietStudioStores(versionDir string) error {
	path := filepath.Join(versionDir, "ClientSettings", "ClientAppSettings.json")
	data, err := os.ReadFile(path)

	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	var flags map[string]json.RawMessage

	if err := json.Unmarshal(data, &flags); err != nil {
		return err
	}

	if flags == nil || flags["FLogDataStore"] == nil || string(flags["FLogDataStore"]) == `"0"` || string(flags["FLogDataStore"]) == "0" {
		return nil
	}

	flags["FLogDataStore"] = json.RawMessage(`"0"`)

	safe, err := json.MarshalIndent(flags, "", "\t")
	if err != nil {
		return err
	}

	file, err := os.CreateTemp(filepath.Dir(path), "studio-flags-*.tmp")
	if err != nil {
		return err
	}

	defer os.Remove(file.Name())

	_, writeErr := file.Write(safe)
	closeErr := file.Close()

	if writeErr != nil {
		return writeErr
	}

	if closeErr != nil {
		return closeErr
	}

	return os.Rename(file.Name(), path)
}
