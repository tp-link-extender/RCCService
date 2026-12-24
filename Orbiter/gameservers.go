package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
)

type (
	// Status is a gameserver's state, as the Site reads it: 0 closed, 1 starting, 2 running
	Status uint8

	// gameserver is one hosted place, either a Studio process or an RCC job
	gameserver struct {
		id, pid int
		startTime int64
		engine string
		relay *udpRelay
		cmd *exec.Cmd // studio only
		stopFn func() error
		serveScriptFile string // studio only, the private temp file its -script argument loads
		studioMapFile string // studio only, the private temp copy of its place file, empty when Studio downloads it

		players playerCheck // RCC only

		done chan struct{} // closed once the server has been stopped
		gone chan struct{} // closed once its tracker has finished with it, so its ports are free
		stopOnce sync.Once
		mu sync.Mutex // guards the fields below
		state Status
		lastPush time.Time // any push from the engine walks this forward
		changed chan struct{} // closed and replaced on every state change
	}

	// gameserverInfo is one entry of the Site's gameserver list. Only these fields leave the Orbiter
	gameserverInfo struct {
		Pid int `json:"pid"`
		StartTime int64 `json:"startTime"`
		Status Status `json:"status"`
	}

	// gameserverStart tracks the result of a claimed start until its server is registered or the start fails
	gameserverStart struct {
		done chan struct{}
		server *gameserver // published before done is closed, nil on failure
		previous *gameserver // the closed server still being torn down on this start's ports, if any
		closing bool // guarded by gsMu, set when a close arrives before the server is registered
		cmd *exec.Cmd // guarded by gsMu, the Studio process once it has started
	}
)

const (
	exeName = `MercuryStudioBeta.exe`

	// how long a tracker waits for an RCC job's ready signal
	rccReadyTimeout = 120 * time.Second

	// how long a start waits for the place's previous server to finish closing
	closeTimeout = 10 * time.Second

	// a hosted RCC server is only stopped once the engine has been silent this long. Its heartbeat arrives about every 30 seconds
	rccGracePeriod = 90 * time.Second

	// how long a start waits for the place's port to be free, as a killed Studio can take a moment to let go of it
	portFreeTimeout = 3 * time.Second

	// how many statuses are held for a place that's still starting
	maxPendingStatuses = 16
)

// errClosedWhileStarting marks a start which was closed before its engine was launched
var errClosedWhileStarting = errors.New("closed while it was starting")

const (
	Closed Status = iota
	Starting
	Running
)

// CheckServerUp reports whether a UDP port is already in use, by trying to bind it
func CheckServerUp(port int) bool {
	conn, err := portProbe.ListenPacket(context.Background(), proto, fmt.Sprintf(":%d", port))
	if err != nil {
		return true
	}

	conn.Close()

	return false
}

// waitForFreePort waits up to timeout for a UDP port to be free, and reports whether it is
func waitForFreePort(port int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); CheckServerUp(port); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return false
		}
	}

	return true
}

// info reads what the Site's list needs
func (s *gameserver) info() gameserverInfo {
	s.mu.Lock()

	defer s.mu.Unlock()

	return gameserverInfo{
		Pid: s.pid,
		StartTime: s.startTime,
		Status: s.state,
	}
}

func (s *gameserver) lastPushTime() time.Time {
	s.mu.Lock()

	defer s.mu.Unlock()

	return s.lastPush
}

// setStatus moves the server to next, and reports false once the server is closed, which never reopens
func (s *gameserver) setStatus(next Status) bool {
	s.mu.Lock()

	defer s.mu.Unlock()

	if s.state == Closed {
		return false
	}

	Log(fmt.Sprintf("[status] %d changed: %d -> %d", s.id, s.state, next))

	s.state = next

	if next == Starting || next == Running {
		s.lastPush = time.Now() // covers statuses that constitute liveliness
	}

	close(s.changed)

	s.changed = make(chan struct{})

	return true
}

// status reads the state under the server's lock
func (s *gameserver) status() Status {
	s.mu.Lock()

	defer s.mu.Unlock()

	return s.state
}

// stop closes the server: its state moves to Closed, then the process or job, and the relay are shut down. Calling it again only waits for the first call to finish
func (s *gameserver) stop() {
	s.setStatus(Closed)

	s.stopOnce.Do(func() {
		if s.stopFn != nil {
			if err := s.stopFn(); err != nil {
				Log(c.InRed(fmt.Sprintf("[close] %d failed to close RCC job: %s", s.id, err.Error())))
			}
		}

		if s.cmd != nil && s.cmd.Process != nil {
			s.cmd.Process.Kill()
		}

		s.removeStudioFiles()

		s.relay.close()
		close(s.done)
	})
}

// touch records that the engine has pushed something, which proves it's alive
func (s *gameserver) touch() {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.lastPush = time.Now()
}

// watch returns the current state and a channel closed on its next change
func (s *gameserver) watch() (Status, <-chan struct{}) {
	s.mu.Lock()

	defer s.mu.Unlock()

	return s.state, s.changed
}

func newGameserver(id int, engine string, relay *udpRelay) *gameserver {
	return &gameserver{
		id: id,
		pid: os.Getpid(),
		startTime: time.Now().UnixMilli(),
		engine: engine,
		relay: relay,
		done: make(chan struct{}),
		gone: make(chan struct{}),
		state: Starting,
		changed: make(chan struct{}),
	}
}

// abandonStart releases a claimed start that failed
func (o *orbiter) abandonStart(id int) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if start := o.starting[id]; start != nil {
		close(start.done)
		delete(o.starting, id)
	}
	delete(o.pending, id)
}

// applyStatus acts on a status pushed by a hosted gameserver. The first line of data is the status. A stop runs in the background, as the engine sends its statuses synchronously, and can't close the job while it's still waiting for this one's response
func (o *orbiter) applyStatus(s *gameserver, data []string) {
	status := data[0]

	// any push from the hosted script proves the engine is alive
	s.touch()

	switch status {
	case "Ready":
		Log(c.InGreen(fmt.Sprintf("[hoststatus] %d server is ready", s.id)))

		if s.status() == Starting {
			s.setStatus(Running)
		}
	case "Loaded":
		Log(c.InGreen(fmt.Sprintf("[hoststatus] %d host script loaded", s.id)))
	case "Heartbeat":
	case "PlayerAdded":
		var userID string

		if len(data) > 1 {
			userID = data[1]
		}

		Log(c.InGreen(fmt.Sprintf("[hoststatus] %d player joined: %q", s.id, userID)))
	case "PlayersLeft":
		Log(c.InYellow(fmt.Sprintf("[hoststatus] %d player left", s.id)))
	case "Unoccupied":
		Log(c.InYellow(fmt.Sprintf("[hoststatus] %d server unoccupied, closing job", s.id)))

		go s.stop()
	case "Closed":
		Log(c.InYellow(fmt.Sprintf("[hoststatus] %d server announced its own closure", s.id)))

		go s.stop()
	}
}

// deferOrGet returns the registered server for id, or else stores the status to apply once one is registered (nil). Only a place whose start is in progress can have statuses held for it, and only a few of them, so pings for other ids can't grow the map without bound
func (o *orbiter) deferOrGet(id int, data []string) *gameserver {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if s := o.servers[id]; s != nil {
		return s
	}

	if _, starting := o.starting[id]; !starting || len(o.pending[id]) >= maxPendingStatuses {
		return nil
	}

	o.pending[id] = append(o.pending[id], data)

	return nil
}

// gameserverByID returns the registered server for id (nil if none), and a channel closed when the next server is registered
func (o *orbiter) gameserverByID(id int) (*gameserver, <-chan struct{}) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	return o.servers[id], o.added
}

// requestClose returns the registered server to stop. A place that's still starting has none, so its start is marked instead, and stops its server as soon as there is one
func (o *orbiter) requestClose(id int) *gameserver {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if start := o.starting[id]; start != nil {
		start.closing = true
		return nil
	}

	return o.servers[id]
}

// closeRoute closes a gameserver. Closing one that isn't running also succeeds
func (o *orbiter) closeRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok {
		return
	}

	Log(fmt.Sprintf("[close] %d request received", id))

	if server := o.requestClose(id); server != nil {
		server.stop()
		Log(fmt.Sprintf("[close] %d closed", id))
	}

	w.WriteHeader(http.StatusNoContent)
}

// hostJobSOAP is the OpenJobEx request for a hosted place: the reporting epilogue first, then the host script. The single-pass replacer fills every placeholder at once, so placeholder-like text inside the script is never rewritten.
func (o *orbiter) hostJobSOAP(id int, pingToken, script string) string {
	epilogue := strings.ReplaceAll(hostEpilogue, "_PING_URL", hostpingURL(id, pingToken))
	full := epilogue + "\n\n" + script

	// o.pool.expiration is not the raw env, which uses 0 for "never"
	return strings.NewReplacer("_TASK_ID", xmlText.Replace(strconv.Itoa(id)), "_EXPIRATION", o.pool.expiration, "_HOST_SCRIPT", xmlText.Replace(full)+"  ").Replace(hostTemplate)
}

// listRoute serves the Site's gameserver list: [[placeId, {pid, startTime, status}], ...]
func (o *orbiter) listRoute(w http.ResponseWriter, r *http.Request) {
	o.gsMu.Lock()

	list := make([][2]any, 0, len(o.servers))

	for id, s := range o.servers {
		if info := s.info(); info.Status != Closed {
			list = append(list, [2]any{id, info})
		}
	}
	o.gsMu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	if err := json.NewEncoder(w).Encode(list); err != nil {
		Log(c.InRed("Failed to encode server list: " + err.Error()))
	}
}

// newRCCServer hosts a place as a job on an RCCService instance, through the pool
func (o *orbiter) newRCCServer(id int) (*gameserver, error) {
	relay, err := startRelay(id)
	if err != nil {
		return nil, err
	}

	pingKey := hostPingKey(id)

	pingToken, err := o.issuePingToken(pingKey)
	if err != nil {
		relay.close()
		return nil, err
	}

	script, err := o.composeHostScript(id, pingToken)
	if err != nil {
		o.dropPingToken(pingKey, pingToken)
		relay.close()

		return nil, err
	}

	jobID := strconv.Itoa(id)

	Log(c.InBlue(fmt.Sprintf("Sending host job %d to RCC", id)))

	if err := o.pool.Submit(jobID, "host", o.hostJobSOAP(id, pingToken, script)); err != nil {
		o.dropPingToken(pingKey, pingToken)
		relay.close()

		return nil, fmt.Errorf("start RCC job: %w", err)
	}

	server := newGameserver(id, engineRCC, relay)
	server.stopFn = func() error {
		o.dropPingToken(pingKey, pingToken)
		o.pool.CloseJob("host", jobID)

		return nil
	}

	return server, nil
}

// registerServer makes a started server visible and returns the statuses that arrived before it. It reports false, and registers nothing, when the place was closed while it was starting
func (o *orbiter) registerServer(id int, s *gameserver) (deferred [][]string, ok bool) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	start := o.starting[id]
	if start != nil && start.closing {
		return nil, false
	}

	o.servers[id] = s

	if start != nil {
		start.server = s
		close(start.done)
		delete(o.starting, id)
	}
	close(o.added)

	o.added = make(chan struct{})
	deferred = o.pending[id]

	delete(o.pending, id)

	return deferred, true
}

// removeServer forgets a server once its tracker has finished with it. A newer server under the same id is left alone
func (o *orbiter) removeServer(id int, s *gameserver) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if o.servers[id] == s {
		delete(o.servers, id)
	}
}

// reserveStart claims the start of a place. It reports false when the place is already running or starting, and an error when it can't be started yet. The port check and the claim share one lock, so 2 places on the same port can't both be claimed
func (o *orbiter) reserveStart(id int) (bool, error) {
	port := idToPort(id)

	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if o.stopping {
		return false, errors.New("the Orbiter is shutting down")
	}

	var previous *gameserver

	for other := range o.starting {
		if other != id && idToPort(other) == port {
			return false, fmt.Errorf("gameserver id %d shares port %d with gameserver %d", id, port, other)
		}
	}

	for other, s := range o.servers {
		if idToPort(other) != port {
			continue
		}

		if s.status() == Closed {
			previous = s
		} else if other != id {
			return false, fmt.Errorf("gameserver id %d shares port %d with gameserver %d", id, port, other)
		}
	}

	if s := o.servers[id]; s != nil && s.status() != Closed {
		return false, nil
	}

	if start := o.starting[id]; start != nil {
		if start.closing {
			return false, fmt.Errorf("gameserver %d is closing", id)
		}

		return false, nil
	}

	// a closed server which is still being torn down must not take the new server's statuses
	delete(o.servers, id)

	o.starting[id] = &gameserverStart{
		done: make(chan struct{}),
		previous: previous,
	}

	return true, nil
}

// streamRoute is the public status stream: an SSE event per state change until the server is running
func (o *orbiter) streamRoute(w http.ResponseWriter, r *http.Request) {
	// don't check the IP, this route is public
	w.Header().Set("Access-Control-Allow-Origin", "*")

	id, ok := gameserverID(w, r)
	if !ok {
		return
	}

	server, start := o.streamServer(id)
	if server == nil && start == nil {
		writeError(w, http.StatusNotFound, "gameserver not found for this ID")
		return
	}

	Log(fmt.Sprintf("[stream] %d request received", id))

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	enc := json.NewEncoder(w)

	sendStatus := func(status Status) {
		w.Write([]byte("data: "))
		enc.Encode(status)
		w.Write([]byte{'\n'})
		flusher.Flush()
	}

	if start != nil {
		sendStatus(Starting)

		select {
		case <-start.done:
			server = start.server
		case <-r.Context().Done():
			return
		}

		if server == nil {
			sendStatus(Closed)
			return
		}
	}

	for {
		status, changed := server.watch()

		if start == nil || status != Starting {
			sendStatus(status)
		}

		if status != Starting {
			return
		}

		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// trackRCCJob monitors a hosted RCC gameserver purely on engine pushes: "Ready" (which promotes the server to Running) and periodic "Heartbeat" pings. The port probe isn't used, since RCC's RakNet bindings aren't reliably checkable with test-bind sockets
func (o *orbiter) trackRCCJob(s *gameserver, id int) {
	port := idToPort(id)

	Log(c.InBlue(fmt.Sprintf("[track] %d rcc job - (port %05d) waiting for ready signal...", id, port)))

	// startup: wait for the hosted script's Ready push (or a clean stop)
	start := time.Now()

	for time.Since(start) < rccReadyTimeout {
		time.Sleep(500 * time.Millisecond)

		status := s.status()
		if status == Closed {
			return
		}

		if status == Running {
			Log(c.InGreen(fmt.Sprintf("[track] %d rcc job - (port %05d) engine reported ready", id, port)))
			break
		}
	}

	// if the ready signal never arrives (map failure etc.), the job silently died
	if s.status() != Running {
		Log(c.InRed(fmt.Sprintf("[track] %d rcc job - no ready signal, terminating", id)))
		s.stop()

		return
	}

	for {
		time.Sleep(10 * time.Second)

		if s.status() == Closed {
			return
		}

		if time.Since(s.lastPushTime()) > rccGracePeriod {
			break
		}
	}

	Log(c.InRed(fmt.Sprintf("[track] %d rcc job - no engine activity (last push %s ago), terminating", id, time.Since(s.lastPushTime()).Round(time.Second))))
	s.stop()
}

// trackNetwork decides when a server is up, and when it has gone down
func (o *orbiter) trackNetwork(s *gameserver, id int) {
	if s.engine == engineRCC {
		o.trackRCCJob(s, id)
		return
	}

	port := idToPort(id)

	Log(c.InBlue(fmt.Sprintf("[track] %d network - (port %05d) monitoring network status...", id, port)))

	var up bool

	start := time.Now()

	for i := 0; time.Since(start) < studioStartTimeout; i++ {
		time.Sleep(100 * time.Millisecond)

		if s.status() == Closed {
			return
		}

		if up = CheckServerUp(port); up {
			break
		}

		if i%50 == 0 {
			Log(c.InBlue(fmt.Sprintf("[track] %d waiting for UDP %d after %s - %s", id, port, time.Since(start).Round(time.Second), studioStartupInfo(s.pid))))
		}
	}

	if !up && s.status() != Running {
		Log(c.InRed(fmt.Sprintf("[track] %d UDP %d timeout - %s; terminating Studio", id, port, studioStartupInfo(s.pid))))
		s.stop()

		return
	}

	// The listening Studio has read the script. Remove its server ticket from disk.
	s.removeStudioFiles()

	Log(c.InGreen(fmt.Sprintf("[track] %d network - (port %05d) is up and running", id, port)))

	if s.status() != Running {
		s.setStatus(Running)
	}

	for {
		time.Sleep(10 * time.Second)

		if s.status() == Closed {
			return
		}

		if !CheckServerUp(port) {
			break
		}
	}

	Log(c.InRed(fmt.Sprintf("[track] %d network - (port %05d) appears to be down, terminating", id, port)))
	s.stop()
}

// track watches a gameserver until it ends, then tears it down and forgets it
func (o *orbiter) track(s *gameserver, id int) {
	Log(fmt.Sprintf("[track] %d - tracking started (%s)", id, s.engine))

	go o.trackNetwork(s, id)

	if s.cmd != nil {
		// studio servers exit for themselves
		if err := s.cmd.Wait(); err != nil {
			Log(c.InRed(fmt.Sprintf("[track] %d process - exited with error %s", id, err.Error())))
		} else {
			Log(c.InYellow(fmt.Sprintf("[track] %d process - exited normally", id)))
		}
	} else {
		// RCC-hosted servers wait for the trackers, or a close, to end the job
		<-s.done
		Log(c.InYellow(fmt.Sprintf("[track] %d rcc job - closed", id)))
	}

	// not just setStatus(Closed): the relay and the job must be released too
	s.stop()

	// again now that Studio has exited, as Windows won't remove files that it still had open when it was killed
	s.removeStudioFiles()
	o.removeServer(id, s)
	close(s.gone)
}

// waitForServer returns the server registered for id, waiting up to timeout for one, or until ctx ends
func (o *orbiter) waitForServer(ctx context.Context, id int, timeout time.Duration) *gameserver {
	for deadline := time.After(timeout); ; {
		server, added := o.gameserverByID(id)
		if server != nil {
			return server
		}

		select {
		case <-added:
		case <-deadline:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// hostPingRoute takes a hosted gameserver's status on the loopback listener. Its body is the status line, then an optional user id
func (o *orbiter) hostPingRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok || !o.requirePingToken(w, r, hostPingKey(id)) {
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, hostStatusLimit))
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read status: "+err.Error())
		return
	}

	data := strings.Split(string(body), "\n")
	if !knownHostStatuses[data[0]] {
		writeError(w, http.StatusBadRequest, "unknown status "+strconv.Quote(data[0]))
		return
	}

	Log(c.InGreen(fmt.Sprintf("Host job %d pinged: %s", id, data[0])))

	// a status can beat its server's registration, so it waits briefly, or is kept for later
	server := o.waitForServer(r.Context(), id, serverWait)
	if server == nil {
		if server = o.deferOrGet(id, data); server == nil {
			Log(c.InYellow(fmt.Sprintf("[hoststatus] %d server not yet tracked, deferring status: %s", id, data[0])))
			w.WriteHeader(http.StatusOK)

			return
		}
	}

	o.applyStatus(server, data)
	w.WriteHeader(http.StatusOK)
}

// studioArgv builds Studio's command line, loading its script through a private file so the server ticket stays out of argv
func studioArgv(exePath, serveFile string) []string {
	// Studio resolves dofile through ContentProvider, which treats bare paths as cache keys.
	load := studioScriptArg("rbxasset://" + filepath.Base(serveFile))
	if runtime.GOOS == "windows" {
		// Let Studio process its initial UI events before loading the host and place.
		return []string{exePath, "-testMode", "-script", "delay(1,function() " + load + " end)"}
	}
	return []string{"wine", exePath, "-script", load}
}

// studioScriptArg wraps a script location in the Lua dofile call Studio's -script argument runs
func studioScriptArg(location string) string {
	return fmt.Sprintf("dofile(%s)", luaQuote(location))
}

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

	scriptBody, mapPath, err := o.prepareStudioPlace(exePath, id)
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

	cmd := studioCommand(exePath, serveFile)

	if err := o.launchStudio(id, cmd); err != nil {
		removeServeFile(serveFile)
		removeServeFile(mapPath)
		relay.close()

		return nil, fmt.Errorf("start MercuryStudioBeta.exe: %w", err)
	}

	server := newGameserver(id, engineStudio, relay)
	server.cmd = cmd
	server.pid = cmd.Process.Pid
	server.serveScriptFile = serveFile
	server.studioMapFile = mapPath
	Log(fmt.Sprintf("[start] %d Studio pid %d, version %s, local map %t", id, server.pid, o.version, mapPath != ""))

	return server, nil
}

// waitForPrevious waits for the closed server that a claimed start replaces, which holds its ports until it has been torn down
func (o *orbiter) waitForPrevious(id int) error {
	o.gsMu.Lock()

	previous := o.starting[id].previous

	o.gsMu.Unlock()

	if previous == nil {
		return nil
	}

	select {
	case <-previous.gone:
		return nil
	case <-time.After(closeTimeout):
		return fmt.Errorf("gameserver %d is still closing", previous.id)
	}
}

// newServer starts a gameserver on an engine
func (o *orbiter) newServer(engine string, id int) (*gameserver, error) {
	if engine == engineRCC {
		return o.newRCCServer(id)
	}

	return o.newStudioServer(id)
}

// refuseClosedStart answers a start whose place was closed before it finished
func refuseClosedStart(w http.ResponseWriter, id int) {
	message := fmt.Sprintf("gameserver %d was closed while it was starting", id)

	Log(c.InYellow("[start] " + message))
	writeError(w, http.StatusConflict, message)
}

// startRoute starts a gameserver. Starting a place that's already running, or starting, is not an error
func (o *orbiter) startRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok {
		return
	}

	engine := r.URL.Query().Get("engine")
	if engine == "" {
		engine = o.cfg.DefaultEngine
	}

	if engine != engineStudio && engine != engineRCC {
		writeError(w, http.StatusBadRequest, "engine must be studio or rcc")
		return
	}

	Log(fmt.Sprintf("[start] %d request received (%s)", id, engine))

	claimed, err := o.reserveStart(id)
	if err != nil {
		Log(c.InRed("[start] " + err.Error()))
		writeError(w, http.StatusConflict, err.Error())

		return
	}

	if !claimed {
		Log(fmt.Sprintf("[start] %d already running or starting", id))
		w.WriteHeader(http.StatusAccepted)

		return
	}

	if err := o.waitForPrevious(id); err != nil {
		o.abandonStart(id)
		Log(c.InRed("[start] " + err.Error()))
		writeError(w, http.StatusConflict, err.Error())

		return
	}

	server, err := o.newServer(engine, id)
	if errors.Is(err, errClosedWhileStarting) {
		o.abandonStart(id)
		refuseClosedStart(w, id)

		return
	}

	if err != nil {
		o.abandonStart(id)
		Log(c.InRed(fmt.Sprintf("[start] failed to start gameserver for ID %d: %s", id, err.Error())))
		writeError(w, http.StatusInternalServerError, "failed to start gameserver: "+err.Error())

		return
	}

	deferred, ok := o.registerServer(id, server)
	if !ok {
		// the claim is held until the server is gone, so a new start can't collide with its ports
		server.stop()
		o.track(server, id)
		o.abandonStart(id)

		refuseClosedStart(w, id)

		return
	}

	for _, data := range deferred {
		o.applyStatus(server, data)
	}

	go o.track(server, id)

	Log(fmt.Sprintf("[start] %d started", id))
	w.WriteHeader(http.StatusAccepted)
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

// streamServer returns either a registered gameserver or its in-progress start
func (o *orbiter) streamServer(id int) (*gameserver, *gameserverStart) {
	o.gsMu.Lock()
	defer o.gsMu.Unlock()

	return o.servers[id], o.starting[id]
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

func (s *gameserver) removeStudioFiles() {
	removeServeFile(s.serveScriptFile)
	removeServeFile(s.studioMapFile)
}
