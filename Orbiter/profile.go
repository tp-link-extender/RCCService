package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type (
	profileSession struct {
		mu sync.Mutex
		player string
		latest, committed int
		digest, received [32]byte
		loaded, confirmed, finished bool
	}

	profileGroup struct {
		mu sync.Mutex
		closing bool
		entries map[string]*profileSession
		slots, queue chan struct{}
		traffic storeTraffic
	}
)

const maxProfile = 262_144

var (
	profileTicket = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
	emptyProfile = regexp.MustCompile(`^\s*<Table>\s*<Entry>\s*<Key>__MercuryProfileReady</Key>\s*<Value Type="boolean">true</Value>\s*</Entry>\s*</Table>\s*$`)
)

func (o *orbiter) sendProfile(ctx context.Context, j *storeJob, path, ticket string, body []byte, load bool) ([]byte, int) {
	attempt, cancel := context.WithTimeout(ctx, 3*time.Second)

	defer cancel()

	res, err := o.siteRequest(attempt, "POST", path, bytes.NewReader(body), "Content-Type", "application/octet-stream", launchHeader, j.launch, "X-Mercury-Player-Ticket", ticket)
	if err != nil {
		return nil, 502
	}

	defer res.Body.Close()

	if res.StatusCode >= 400 {
		return nil, res.StatusCode
	}

	if res.StatusCode != 200 {
		return nil, 502
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxProfile+1))
	if err != nil || len(data) > maxProfile || len(data) == 0 || ctx.Err() != nil {
		return nil, 502
	}

	if !load && string(data) != "<Table></Table>" {
		return nil, 502
	}

	if load && !j.profiles.traffic.charge(len(data)) {
		return nil, 429
	}

	return data, 200
}

func profileDigest(body []byte) [32]byte {
	// Studio pretty-prints even an empty profile. Only normalise the reserved
	// marker by itself, never whitespace inside user strings or instance data.
	if emptyProfile.Match(body) {
		return sha256.Sum256(nil)
	}

	return sha256.Sum256(body)
}

// Keep the authenticated loopback routes alive until the host's final snapshots
// have been acknowledged. A crashed host cannot stall retirement indefinitely.
func (g *profileGroup) drain(ctx context.Context, id int, timeout time.Duration) {
	deadline := time.NewTimer(timeout)

	defer deadline.Stop()

	tick := time.NewTicker(25 * time.Millisecond)

	defer tick.Stop()

	for {
		g.mu.Lock()

		g.closing = true
		left := len(g.entries)

		g.mu.Unlock()

		if left == 0 {
			return
		}

		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			Log(fmt.Sprintf("Player profiles: %d unconfirmed at shutdown for place %d", left, id))
			return
		case <-tick.C:
		}
	}
}

func (g *profileGroup) init() {
	g.entries = make(map[string]*profileSession)
	g.slots = make(chan struct{}, 8)
	g.queue = make(chan struct{}, 1_024)
}

func (g *profileGroup) lookup(ticket, player string, load bool) *profileSession {
	g.mu.Lock()

	defer g.mu.Unlock()

	p := g.entries[ticket]

	if load {
		if g.closing || p != nil || len(g.entries) >= 1_024 {
			return nil
		}

		p = {
			player: player,
		}
		g.entries[ticket] = p
	}

	if p == nil || p.player != player {
		return nil
	}

	return p
}

func (g *profileGroup) remove(ticket string, p *profileSession) {
	g.mu.Lock()

	defer g.mu.Unlock()

	if g.entries[ticket] == p {
		delete(g.entries, ticket)
	}
}

// Keep the RCC DataStore token out of native Player request URLs.
func rccProfileToken(storeToken string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("player-profile:"+storeToken)))
}

func (o *orbiter) profileJob(id int, r *http.Request) *storeJob {
	token := r.PathValue("profileToken")
	if token == "" {
		return o.storeFor(id, true, r.PathValue("token"))
	}

	o.storeMu.Lock()

	defer o.storeMu.Unlock()

	job := o.stores[id]
	if job == nil || job.studio || job.ctx.Err() != nil || subtle.ConstantTimeCompare([]byte(token), []byte(rccProfileToken(job.token))) != 1 {
		return nil
	}

	return job
}

func (o *orbiter) profileStatus(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.URL.Query().Get("placeId"))
	j := o.profileJob(id, r)

	if j == nil {
		writeError(w, 404, "not found")
		return
	}

	j.profiles.mu.Lock()

	closing := j.profiles.closing

	j.profiles.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")

	if closing {
		io.WriteString(w, "flush")
	} else {
		io.WriteString(w, "running")
	}
}

func readProfile(w http.ResponseWriter, r *http.Request) ([]byte, int) {
	var source io.Reader = http.MaxBytesReader(w, r.Body, maxProfile)

	if encoding := r.Header.Get("Content-Encoding"); encoding != "" {
		if r.Method != "POST" || !strings.EqualFold(encoding, "gzip") {
			return nil, 400
		}

		z, err := gzip.NewReader(source)
		if err != nil {
			return nil, 400
		}

		defer z.Close()

		source = io.LimitReader(z, maxProfile+1)
	}

	body, err := io.ReadAll(source)
	if err != nil || len(body) > maxProfile {
		return nil, 413
	}

	return body, 200
}

// PlayerAdded can start a load while the host receipt is still in flight. Never hold the relay lock while waiting for the Site.
func (r *udpRelay) waitForJoin(ctx context.Context, job *storeJob, ticket string) bool {
	r.mu.Lock()
	p := r.peers[ticket]
	live := !r.closed && p != nil && p.job == job && p.live()
	r.mu.Unlock()
	if !live {
		return false
	}
	select {
	case <-p.joined:
		return true
	case <-p.done:
	case <-ctx.Done():
	}
	return false
}

func (o *orbiter) profileRoute(w http.ResponseWriter, r *http.Request) {
	load := r.Method == "GET"
	if !load && r.Method != "POST" {
		writeError(w, 405, "invalid method")
		return
	}

	q, parseErr := url.ParseQuery(r.URL.RawQuery)
	id, err := strconv.Atoi(q.Get("placeId"))
	job := o.profileJob(id, r)

	if parseErr != nil || err != nil || id < 1 || job == nil {
		writeError(w, 404, "not found")
		return
	}

	ticket, player := q.Get("ticket"), q.Get("userId")
	seq, err := strconv.Atoi(q.Get("sequence"))
	final := q.Get("final") == "1"

	if err != nil || seq < 0 || seq > 999_999_999 || load != (seq == 0) || !profileTicket.MatchString(ticket) || player == "" || q.Has("final") && (!final || load || len(q["final"]) != 1) {
		writeError(w, 400, "invalid profile")
		return
	}

	q.Del("final")

	if len(q) != 4 || len(q["ticket"]) != 1 || len(q["placeId"]) != 1 || len(q["userId"]) != 1 || len(q["sequence"]) != 1 {
		writeError(w, 400, "invalid profile")
		return
	}

	q.Del("ticket")

	g := &job.profiles

	select {
	case g.queue <- {}:
		defer func() {
			<-g.queue
		}()
	default:
		Log(fmt.Sprintf("Player profile queue full for place %d", id))
		writeError(w, 429, "busy")

		return
	}

	p := g.lookup(ticket, player, load)
	if p == nil {
		writeError(w, 403, "inactive profile")
		return
	}

	status := http.StatusServiceUnavailable

	defer func() {
		if status != 200 {
			Log(fmt.Sprintf("Player profile request failed for place %d (load=%t final=%t status=%d)", id, load, final, status))

			if load {
				g.remove(ticket, p)
			} else if final {
				// Retain an unconfirmed leave during its retry window only.
				time.AfterFunc(90*time.Second, func() {
					g.remove(ticket, p)
				})
			}
		}
	}()

	controller := http.NewResponseController(w)

	controller.SetReadDeadline(time.Now().Add(o.storeReadTimeout))
	controller.SetWriteDeadline(time.Now().Add(20 * time.Second))

	// The engine ignores the HTTP result and may disconnect immediately after
	// posting. Once received, a save belongs to the launch, not that socket.
	ctx, cancel := context.WithTimeout(job.ctx, 12*time.Second)

	defer cancel()

	p.mu.Lock()

	defer p.mu.Unlock()

	if p.finished || ctx.Err() != nil || !load && (!p.loaded || seq < p.latest) {
		status = 409

		writeError(w, status, "stale profile")

		return
	}

	if load {
		server, _ := o.gameserverByID(id)
		if server != nil && server.relay != nil && !server.relay.waitForJoin(ctx, job, ticket) {
			status = http.StatusForbidden
			writeError(w, status, "unconfirmed player")
			return
		}
	}

	for _, pool := range []chan struct{}{g.slots, o.profileSlots} {
		select {
		case pool <- struct{}{}:
			defer func() {
				<-pool
			}()
		case <-ctx.Done():
			writeError(w, status, "busy")
			return
		}
	}

	body, code := readProfile(w, r)
	if code == 200 && load != (len(body) == 0) {
		code = 400
	}

	if code != 200 {
		status = code

		writeError(w, status, "invalid body")

		return
	}

	if !g.traffic.charge(len(body) + len(r.URL.RawQuery)) {
		status = 429

		writeError(w, status, "budget exceeded")

		return
	}

	data := []byte("<Table></Table>")
	digest := profileDigest(body)

	if !load {
		if seq == p.latest && digest != p.received {
			status = 409

			writeError(w, status, "sequence conflict")

			return
		}

		p.latest = seq
		p.received = digest
	}

	if load || !p.confirmed || digest != p.digest {
		op := "profileSave"

		if load {
			op = "profileLoad"
		}

		path := "/persistence/" + op + "?" + q.Encode()
		p.confirmed = false

		for attempt := range 3 {
			data, status = o.sendProfile(ctx, job, path, ticket, body, load)

			if load || status < 500 && status != 429 || attempt == 2 {
				break
			}

			select {
			case <-ctx.Done():
				writeError(w, status, "profile unavailable")
				return
			case <-time.After(time.Duration(100<<attempt) * time.Millisecond):
			}
		}

		if status != 200 {
			writeError(w, status, "profile unavailable")
			return
		}

		if load {
			digest = profileDigest(data)
			p.loaded = true

			// A player can disconnect before the host receives the profile. In
			// that case neither the first autosave nor a leave snapshot arrives.
			time.AfterFunc(2*time.Minute, func() {
				p.mu.Lock()

				defer p.mu.Unlock()

				if !p.finished && p.latest == 0 {
					p.finished = true

					g.remove(ticket, p)
				}
			})
		}
	} else {
		status = 200
	}

	p.confirmed = true
	p.digest = digest
	p.committed = seq

	if final && p.committed == p.latest {
		p.finished = true

		g.remove(ticket, p)
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/xml")
	w.Write(data)
}
