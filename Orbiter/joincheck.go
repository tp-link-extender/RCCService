package main

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func (o *orbiter) hostJob(w http.ResponseWriter, r *http.Request) (int, *storeJob, bool) {
	if strings.HasPrefix(r.URL.Path, "/studio/") {
		id, err := strconv.Atoi(r.URL.Query().Get("placeId"))
		job := o.storeFor(id, true, r.PathValue("token"))
		if err != nil || id < 1 || job == nil {
			http.NotFound(w, r)
			return 0, nil, false
		}
		return id, job, true
	}
	id, ok := gameserverID(w, r)
	if !ok {
		return 0, nil, false
	}
	o.storeMu.Lock()
	job := o.stores[id]
	o.storeMu.Unlock()
	if !o.requirePingToken(w, r, hostPingKey(id)) {
		return 0, nil, false
	}
	return id, job, true
}

// Caller holds the relay lock.
func (p *relayPeer) live() bool {
	if !p.ready || p.job.ctx.Err() != nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// The engine reports the source port of the connected loopback socket. No Client field chooses the session.
// The caller holds r.mu.
func (r *udpRelay) matchPeer(job *storeJob, port, userID int, username string) *relayPeer {
	if r.closed {
		return nil
	}
	for _, p := range r.peers {
		if p.job == job && p.live() && !p.bound && p.UserID == userID && p.Username == username &&
			p.udp.LocalAddr().(*net.UDPAddr).Port == port {
			return p
		}
	}
	return nil
}

// A late response or an RCC disconnect must release just the connection which was checked.
// The timer captures the peer itself, so a new connection can never inherit an earlier timeout.
func (r *udpRelay) bindRCC(job *storeJob, port, userID int, username string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.matchPeer(job, port, userID, username)
	if p == nil || job.studio {
		return ""
	}
	p.bound = true
	p.rccReceipt = time.AfterFunc(time.Second, p.stop)
	return p.Session
}

func (r *udpRelay) confirmRCC(job *storeJob, port, userID int, username, session string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.peers[session]
	if r.closed || p == nil || p.job != job || job.studio || !p.bound || !p.live() ||
		p.UserID != userID || p.Username != username || p.udp.LocalAddr().(*net.UDPAddr).Port != port ||
		p.rccReceipt == nil || !p.rccReceipt.Stop() {
		return false
	}
	p.rccReceipt = nil
	close(p.hostReceipt)
	return true
}

// Reserve a small number of RCC HTTP requests for overflow. The response indices name only entries in this request.
// The same checks and receipt deadlines apply to individual and grouped joins.
func (r *udpRelay) rccBatch(job *storeJob, w http.ResponseWriter, req *http.Request, receipts bool) string {
	const limit = maxRelaySessions * 128
	raw, err := readCallbackBody(w, req, limit)
	if err != nil || len(raw) == 0 || len(raw) > limit {
		return "NO"
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) > maxRelaySessions {
		return "NO"
	}
	var response strings.Builder
	response.WriteString("OK")
	for i, line := range lines {
		fields := strings.Split(line, " ")
		if len(line) > 128 || (!receipts && len(fields) != 3) || (receipts && len(fields) != 4) {
			continue
		}
		port, portErr := strconv.Atoi(fields[0])
		id, idErr := strconv.Atoi(fields[1])
		name, nameErr := url.QueryUnescape(fields[2])
		if portErr != nil || port < 1 || port > 65535 || idErr != nil || id < 1 || nameErr != nil || name == "" {
			continue
		}
		if receipts {
			if codePattern.MatchString(fields[3]) {
				r.confirmRCC(job, port, id, name, fields[3])
			}
		} else if session := r.bindRCC(job, port, id, name); session != "" {
			response.WriteString("\n" + strconv.Itoa(i+1) + " " + session)
		}
	}
	return response.String()
}

func (o *orbiter) validateJoinRoute(w http.ResponseWriter, req *http.Request) {
	id, job, ok := o.hostJob(w, req)
	if !ok {
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	server, _ := o.gameserverByID(id)
	if job != nil && !job.studio && server != nil && server.relay != nil && server.status() == Running {
		query := req.URL.Query()
		port, _ := strconv.Atoi(query.Get("port"))
		userID, _ := strconv.Atoi(query.Get("userId"))
		switch query.Get("action") {
		case "":
			if session := server.relay.bindRCC(job, port, userID, query.Get("username")); session != "" {
				io.WriteString(w, "OK "+session)
				return
			}
		case "batch", "receipts":
			io.WriteString(w, server.relay.rccBatch(job, w, req, query.Get("action") == "receipts"))
			return
		case "confirm":
			session, err := io.ReadAll(io.LimitReader(req.Body, 21))
			if err == nil && codePattern.Match(session) && server.relay.confirmRCC(job, port, userID, query.Get("username"), string(session)) {
				io.WriteString(w, "OK")
				return
			}
		}
	}
	io.WriteString(w, "NO")
}
