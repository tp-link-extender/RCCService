package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	c "github.com/TwiN/go-color"
)

// errClosedWhileStarting marks a start which was closed before its engine was launched
var errClosedWhileStarting = errors.New("closed while it was starting")

// abandonStart releases a claimed start that failed
func (o *orbiter) abandonStart(id int) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if start := o.starting[id]; start != nil {
		// A replacement can time out before its predecessor has actually exited.
		if old := start.previous; old != nil && old.id == id {
			select {
			case <-old.gone:
			default:
				o.servers[id] = old
			}
		}
		close(start.done)
		delete(o.starting, id)
	}

	delete(o.pending, id)
}

// applyStatus acts on a status pushed by a hosted gameserver. The first line of data is the status. A stop runs in the background, as the engine sends its statuses synchronously, and can't close the job while it's still waiting for this one's response
func (*orbiter) applyStatus(s *gameserver, data []string) {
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
			list = append(list, {id, info})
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

	store := o.startStore(id, false)

	script, err := o.composeHostScript(id, pingToken, store)
	if err != nil {
		o.dropPingToken(pingKey, pingToken)
		o.stopStore(id, store)
		relay.close()

		return nil, err
	}

	jobID := strconv.Itoa(id)

	Log(c.InBlue(fmt.Sprintf("Sending host job %d to RCC", id)))

	if err := o.pool.Submit(jobID, "host", o.hostJobSOAP(id, pingToken, script)); err != nil {
		o.dropPingToken(pingKey, pingToken)
		o.stopStore(id, store)
		relay.close()

		return nil, fmt.Errorf("start RCC job: %w", err)
	}

	server := newGameserver(id, engineRCC, relay)
	server.stopFn = func() error {
		o.dropPingToken(pingKey, pingToken)
		o.stopStore(id, store)
		return o.pool.CloseJob("host", jobID)
	}

	return server, nil
}

// newServer starts a gameserver on an engine
func (o *orbiter) newServer(engine string, id int) (*gameserver, error) {
	if engine == engineRCC {
		return o.newRCCServer(id)
	}

	return o.newStudioServer(id)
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

// reserveStart claims the start of a place. It reports false when the place is already running or starting, and an error when it can't be started yet. The port check and the claim share one lock, so 2 places on the same port can't both be claimed
func (o *orbiter) reserveStart(id int) (bool, error) {
	port := idToPort(id)

	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	if o.stopping {
		return false, errors.New("the Orbiter is shutting down")
	}

	if o.draining[id] {
		return false, errors.New("the gameserver is draining")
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

	o.starting[id] = {
		done: make(chan struct{}),
		previous: previous,
	}

	return true, nil
}

// streamServer returns either a registered gameserver or its in-progress start
func (o *orbiter) streamServer(id int) (*gameserver, *gameserverStart) {
	o.gsMu.Lock()

	defer o.gsMu.Unlock()

	return o.servers[id], o.starting[id]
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
		w.Write({'\n'})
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

	if err := o.pool.confirmHostStopped(r.Context(), id, true); err != nil {
		o.abandonStart(id)
		writeError(w, http.StatusConflict, "previous host has not stopped")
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
