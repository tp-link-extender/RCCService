package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	c "github.com/TwiN/go-color"
)

// launchStudio starts the Studio process of a claimed start, unless the place has been closed since. It holds gsMu, so a shutdown either prevents the process or knows of it
func (o *orbiter) launchStudio(id int, cmd *exec.Cmd) error {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	start := o.starting[id]
	if start.closing {
		return errClosedWhileStarting
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	start.cmd = cmd

	return nil
}

// removeServeFile deletes a Studio serve script file, logging any failure other than the file already being gone
func removeServeFile(path string) {
	if path == "" {
		return
	}

	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		Log(c.InRed("Failed to remove Studio serve script file: " + err.Error()))
	}
}

func (g *gameserver) removeStudioFiles() {
	removeServeFile(g.serveScriptFile)
	removeServeFile(g.studioMapFile)
}

// studioScriptArg wraps a script location in the Lua dofile call Studio's -script argument runs
func studioScriptArg(location string) string {
	return fmt.Sprintf("dofile(%s)", luaQuote(location))
}

// studioArgv builds Studio's command line, loading its script through a private file so the server ticket stays out of argv
func studioArgv(exePath, serveFile string) []string {
	// Studio resolves dofile through ContentProvider, which treats bare paths as cache keys.
	load := studioScriptArg("rbxasset://" + filepath.Base(serveFile))

	if runtime.GOOS == "windows" {
		// Let Studio process its initial UI events before loading the host and place.
		return {exePath, "-testMode", "-script", "delay(1,function() " + load + " end)"}
	}

	return {"wine", exePath, "-script", load}
}

func studioCommand(exePath, serveFile string) *exec.Cmd {
	argv := studioArgv(exePath, serveFile)
	cmd := childExec(argv[0], argv[1:]...)
	cmd.Dir = filepath.Dir(exePath)
	// Orbiter owns this process. Do not redirect it through the desktop launcher
	// or initialise the shared Chromium profile for a hosted place.
	cmd.Env = append(cmd.Env, "MERCURY_STUDIO_LAUNCHED=1", "MARINER_WEBVIEW_CEF=0")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	return cmd
}

// writeStudioServeFile places the signed Site response in this Studio version's local asset folder.
func writeStudioServeFile(exePath string, script []byte) (string, error) {
	if !bytes.HasPrefix(script, []byte("--rbxsig%")) {
		return "", fmt.Errorf("missing Studio script signature header")
	}

	dir := filepath.Join(filepath.Dir(exePath), "content")

	f, err := os.CreateTemp(dir, "studio-serve-*.lua")
	if err != nil {
		return "", fmt.Errorf("create serve script file: %w", err)
	}

	path := f.Name()

	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			f.Close()
			os.Remove(path)

			return "", fmt.Errorf("secure serve script file: %w", err)
		}
	}

	if _, err := f.Write(script); err != nil {
		f.Close()
		os.Remove(path)

		return "", fmt.Errorf("write serve script file: %w", err)
	}

	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("close serve script file: %w", err)
	}

	return path, nil
}

// newStudioServer starts a 2013 Studio process with the place's serve script
func (o *orbiter) newStudioServer(id int) (*gameserver, error) {
	exePath, err := filepath.Abs(filepath.Join(versionPathStart+o.version, exeName))
	if err != nil {
		return nil, fmt.Errorf("resolve Studio path: %w", err)
	}

	// eh it still (kinda) makes sense to have this stat
	if _, err := os.Stat(exePath); err != nil {
		return nil, fmt.Errorf("retrieve studio executable metadata: %w", err)
	}

	// the tracker takes a bound port to mean that Studio is up, so one held by something else, such as a Studio which outlived a crashed Orbiter, would pass for the new server
	if port := idToPort(id); !waitForFreePort(port, portFreeTimeout) {
		return nil, fmt.Errorf("port %d is already in use", port)
	}

	relay, err := startRelay(id)
	if err != nil {
		return nil, err
	}

	store := o.startStore(id, true)

	var started bool

	defer func() {
		if !started {
			o.stopStore(id, store)
		}
	}()

	scriptBody, mapPath, err := o.prepareStudioPlace(exePath, id, store)
	if err != nil {
		relay.close()
		return nil, fmt.Errorf("prepare Studio place: %w", err)
	}

	serveFile, err := writeStudioServeFile(exePath, scriptBody)
	if err != nil {
		removeServeFile(mapPath)
		relay.close()

		return nil, fmt.Errorf("write Studio serve script file: %w", err)
	}

	guard, err := relay.startStudioAdmission(store)
	if err != nil {
		removeServeFile(serveFile)
		removeServeFile(mapPath)
		relay.close()
		return nil, fmt.Errorf("prepare Studio admission: %w", err)
	}
	cmd := studioCommand(exePath, serveFile)
	cmd.Env = append(cmd.Env, studioAdmissionEnv+"="+guard)

	if err := o.launchStudio(id, cmd); err != nil {
		removeServeFile(serveFile)
		removeServeFile(mapPath)
		relay.close()

		return nil, fmt.Errorf("start MercuryStudioBeta.exe: %w", err)
	}

	server := newGameserver(id, engineStudio, relay)
	server.admission = &store.admission
	server.stopFn = func() error {
		o.stopStore(id, store)
		return nil
	}
	started = true
	server.cmd = cmd
	server.pid = cmd.Process.Pid
	server.serveScriptFile = serveFile
	server.studioMapFile = mapPath

	Log(fmt.Sprintf("[start] %d Studio pid %d, version %s, local map %t", id, server.pid, o.version, mapPath != ""))

	return server, nil
}
