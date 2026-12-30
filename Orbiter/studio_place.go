package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

func (o *orbiter) downloadStudioPlace(id int, dst io.Writer) error {
	// Match the Site's publish limit and reject login pages and empty responses.
	const maxPlaceBytes = 100_000_000

	res, err := o.siteRequest(context.Background(), http.MethodGet, fmt.Sprintf("/game/%d", id), nil)
	if err != nil {
		return err
	}

	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("Site returned HTTP %d", res.StatusCode)
	}

	reader := bufio.NewReader(res.Body)
	header, err := reader.Peek(4_096)

	if err != nil && err != io.EOF {
		return err
	}

	if !bytes.Contains(header, []byte("<roblox")) {
		return fmt.Errorf("expected a Roblox place file")
	}

	n, err := io.Copy(dst, io.LimitReader(reader, maxPlaceBytes+1))
	if err != nil {
		return err
	}

	if n > maxPlaceBytes {
		return fmt.Errorf("place exceeds 100 MB")
	}

	return nil
}

// Let the Site sign the final local map URL. Older Sites ignore the header
// and keep their own download URL, so their signed bytes are left intact.
func (o *orbiter) prepareStudioPlace(exePath string, id int, store *storeJob) ([]byte, string, error) {
	f, err := os.CreateTemp(filepath.Join(filepath.Dir(exePath), "content"), "studio-map-*.rbxl")
	if err != nil {
		return nil, "", err
	}

	var keep bool

	defer func() {
		if !keep {
			f.Close()
			removeServeFile(f.Name())
		}
	}()

	name := filepath.Base(f.Name())

	script, err := o.fetchServeScriptForMap(id, name, store)
	if err != nil {
		return nil, "", err
	}

	if !bytes.Contains(script, []byte("rbxasset://"+name)) {
		Log(fmt.Sprintf("[start] %d Site supplied a remote map URL; Studio will download the place", id))
		return script, "", nil
	}

	if err := o.downloadStudioPlace(id, f); err != nil {
		return nil, "", fmt.Errorf("download place %d: %w", id, err)
	}

	if err := f.Close(); err != nil {
		return nil, "", err
	}

	keep = true

	return script, f.Name(), nil
}
