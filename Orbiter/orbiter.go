package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
)

// orbiter holds everything the three listeners share
type orbiter struct {
	cfg config
	version string
	pool *pool
	site *http.Client
	// gameservers, keyed by place id. gsMu guards the maps and the channel below, and is taken before any gameserver's own mutex, never after
	gsMu sync.Mutex
	servers map[int]*gameserver
	starting map[int]*gameserverStart // ids with a start in progress
	draining map[int]bool // blocks starts until the purge shutdown has been verified
	pending map[int][][]string // statuses that arrived before their server was registered
	added chan struct{} // closed and replaced whenever a server is registered
	stopping bool // set once the Orbiter is shutting down, when nothing new may start

	// loopback callback tokens, keyed by hostPingKey or renderPingKey (see pingtoken.go)
	pingMu sync.Mutex
	pingTokens map[string]string
	storeMu sync.Mutex
	stores map[int]*storeJob
	handshakes chan struct{}
	joins      sourceLimits
	storeSlots, profileSlots chan struct{}
	storeReadTimeout time.Duration
}

const (
	loopbackPort = 64_990 // RCC scripts, on this machine only
	privatePort = 64_991 // the Site
	publicPort = 64_992 // browsers, in dev only; production serves gs.{DOMAIN} on 443
	loopbackAddr = "127.0.0.1:64990"
	defaultPrivateAddr = "127.0.0.1:64991"
	publicAddr = ":64992"
	// render ids are SurrealDB record ids
	maxRenderIDLength = 64
	// the callbacks a gameserver sends are a word and maybe a user id, so anything bigger is junk
	hostStatusLimit = 4_096
	// how long a host ping waits for a server that's still being registered
	serverWait = 2 * time.Second
)

var (
	renderIDPattern = regexp.MustCompile("^[A-Za-z0-9_-]{1," + strconv.Itoa(maxRenderIDLength) + "}$")
	// knownHostStatuses are the statuses hosted gameservers push to the loopback hostping route
	knownHostStatuses = map[string]bool{
		"Closed": true,
		"Heartbeat": true,
		"Loaded": true,
		"PlayerAdded": true,
		"PlayersLeft": true,
		"Ready": true,
		"Unoccupied": true,
	}
)

// keyMatches reports whether the request carries the configured bearer. An unset key matches nothing
func keyMatches(r *http.Request, key string) bool {
	if key == "" {
		return false
	}

	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")

	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(key)) == 1
}

func newOrbiter(cfg config, version string) *orbiter {
	privatePortReserved := privatePort

	if port, err := addrPort(cfg.PrivateAddr); err == nil {
		privatePortReserved = port
	}

	return {
		cfg: cfg,
		version: version,
		pool: newPool(cfg, loopbackPort, privatePortReserved, publicPort),
		site: {
			Timeout: 60 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		servers: make(map[int]*gameserver),
		starting: make(map[int]*gameserverStart),
		draining: make(map[int]bool),
		pending: make(map[int][][]string),
		added: make(chan struct{}),
		pingTokens: make(map[string]string),
		stores: make(map[int]*storeJob),
		handshakes: make(chan struct{}, 64),
		storeSlots: make(chan struct{}, 64),
		profileSlots: make(chan struct{}, 64),
		storeReadTimeout: 10 * time.Second,
	}
}

// loopbackMux serves hosted RCC and Studio jobs on 127.0.0.1 only.
func (o *orbiter) loopbackMux() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /ping/{id}/{token}", o.renderPingRoute)
	mux.HandleFunc("POST /hostping/{id}/{token}", o.hostPingRoute)
	mux.HandleFunc("POST /studio/{token}/admission-ready", o.studioAdmissionReady)
	mux.HandleFunc("POST /studio/{token}/checkplayers", o.checkPlayersRoute)
	mux.HandleFunc("POST /validatejoin/{id}/{token}", o.validateJoinRoute)
	mux.HandleFunc("POST /checkplayers/{id}/{token}", o.checkPlayersRoute)
	mux.HandleFunc("POST /persistence/{operation}", o.persistenceRoute)
	mux.HandleFunc("GET /studio/{token}/game/GetAllowedExperimentalFeatures", o.studioFeatures)
	mux.HandleFunc("GET /studio/{token}/persistence/get", o.persistenceRoute)
	mux.HandleFunc("GET /studio/{token}/persistence/profile", o.profileRoute)
	mux.HandleFunc("POST /studio/{token}/persistence/profile", o.profileRoute)
	mux.HandleFunc("GET /studio/{token}/profiles/status", o.profileStatus)
	mux.HandleFunc("GET /rcc/{profileToken}/persistence/profile", o.profileRoute)
	mux.HandleFunc("POST /rcc/{profileToken}/persistence/profile", o.profileRoute)
	mux.HandleFunc("GET /rcc/{profileToken}/profiles/status", o.profileStatus)
	mux.HandleFunc("POST /studio/{token}/persistence/{operation}", o.persistenceRoute)

	return mux
}

// publicMux serves status streams and the authenticated game tunnel.
func (o *orbiter) publicMux() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /relay", o.relayRoute)
	mux.HandleFunc("GET /{id}", o.streamRoute)

	return mux
}

// shutdown stops the engines the Orbiter started, which would otherwise outlive it and keep their ports
func (o *orbiter) shutdown() {
	o.gsMu.Lock()

	o.stopping = true

	for _, start := range o.starting {
		start.closing = true

		// started, but not registered yet
		if start.cmd != nil {
			start.cmd.Process.Kill()
		}
	}

	studios := make([]*gameserver, 0, len(o.servers))

	for _, s := range o.servers {
		if s.engine == engineStudio {
			studios = append(studios, s)
		}
	}
	o.gsMu.Unlock()
	o.stopAllStores()

	for _, s := range studios {
		s.stop()
	}
	// RCC gameservers end with their instances
	o.pool.shutdown()
}

// siteRequest calls a path on the Site with the Orbiter's key. The caller closes the response's body
func (o *orbiter) siteRequest(ctx context.Context, method, path string, body io.Reader, headers ...string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, o.cfg.SiteURL+path, body)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+o.cfg.Key)

	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	return o.site.Do(req)
}

// writeError sends the contract's error body: {"error": "<message>"}
func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// gameserverID reads the place id in the path, a positive decimal integer
func gameserverID(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "gameserver id must be a positive integer")
		return 0, false
	}

	return id, true
}

// requireKey guards a route with the bearer key, failing closed
func (o *orbiter) requireKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !keyMatches(r, o.cfg.Key) {
			Log(c.InRed("Rejected " + r.Method + " " + r.URL.EscapedPath() + ": missing or wrong bearer"))
			writeError(w, http.StatusUnauthorized, "missing or wrong bearer token")

			return
		}

		next(w, r)
	}
}

// privateMux is the Site's listener, :64991. Everything on it needs the key
func (o *orbiter) privateMux() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /revoke", o.requireKey(o.revokeRoute))
	mux.HandleFunc("POST /render/{id}", o.requireKey(o.renderStartRoute))
	mux.HandleFunc("GET /gameservers", o.requireKey(o.listRoute))
	mux.HandleFunc("PUT /gameserver/{id}", o.requireKey(o.startRoute))
	mux.HandleFunc("DELETE /gameserver/{id}", o.requireKey(o.closeRoute))
	mux.HandleFunc("DELETE /gameserver/{id}/drain", o.requireKey(o.drainRoute))

	return mux
}

// renderID reads and validates the render id in the path
func renderID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !renderIDPattern.MatchString(id) {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("render id must be 1 to %d characters of A-Z, a-z, 0-9, _ or -", maxRenderIDLength))
		return "", false
	}

	return id, true
}
