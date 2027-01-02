package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	proto            = "udp4"
	proxyOffset      = 25000
	maxRelaySessions = 256
	maxSessionsPerIP = 16
	maxDatagram      = 65507
	leaseLimit       = 25 * time.Second
)

var codePattern = regexp.MustCompile("^[a-z0-9]{20}$")

func idToPort(id int) int {
	return 10000 + id%proxyOffset
}

type identity struct {
	Account  string
	PlaceID  int
	Session  string
	UserID   int
	Username string
}

// The only external endpoint is WSS. Each authorised socket has its own connected loopback UDP socket.
type relayPeer struct {
	identity
	connection, ip                string
	job                           *storeJob
	ws                            *websocket.Conn
	udp                           *net.UDPConn
	cancel                        context.CancelFunc
	done                          chan struct{}
	hostReceipt, joined           chan struct{} // closed by the host callback and the Site acknowledgement, respectively
	once                          sync.Once
	ready, pending, staged, bound bool // guarded by udpRelay.mu
	studioReady                   chan struct{}
	rccReceipt                    *time.Timer // guarded by udpRelay.mu
}

func (p *relayPeer) stop() {
	p.once.Do(func() {
		close(p.done)
		p.cancel()
		p.udp.Close()
		p.ws.Close()
	})
}

type udpRelay struct {
	mu     sync.Mutex
	closed bool
	peers  map[string]*relayPeer
	joins  joinBudget
}

func startRelay(id int) (*udpRelay, error) {
	return &udpRelay{peers: make(map[string]*relayPeer)}, nil
}

func (r *udpRelay) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, p := range r.peers {
		p.stop()
	}
}

func (r *udpRelay) register(p *relayPeer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || len(r.peers) >= maxRelaySessions || r.peers[p.Session] != nil {
		return false
	}
	count := 0
	for _, other := range r.peers {
		if other.ip == p.ip {
			count++
		}
	}
	if count >= maxSessionsPerIP || !r.joins.allow(time.Now(), 32, 16) {
		return false
	}
	p.hostReceipt = make(chan struct{})
	p.joined = make(chan struct{})
	r.peers[p.Session] = p
	return true
}

func (r *udpRelay) remove(p *relayPeer) {
	p.stop()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.peers[p.Session] == p {
		if p.pending {
			p.job.admission.enqueue(p.studioFrame('-'))
		}
		delete(r.peers, p.Session)
	}
}

func (r *udpRelay) activate(p *relayPeer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.peers[p.Session] != p || p.job.ctx.Err() != nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		p.ready = true
		return true
	}
}

func (o *orbiter) decision(ctx context.Context, action, connection string, fields ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	headers := []string{"Content-Type", "application/octet-stream", "X-Mercury-Action", action, "X-Mercury-Connection", connection}
	res, err := o.siteRequest(ctx, http.MethodPost, "/api/game/validatejoin", nil, append(headers, fields...)...)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusForbidden {
		return nil, errDenied
	}
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("admission unavailable")
	}
	return io.ReadAll(io.LimitReader(res.Body, 2048))
}

var errDenied = errors.New("admission denied")

func (o *orbiter) authorise(ctx context.Context, p *relayPeer, action string) error {
	year := "2016"
	if p.job.studio {
		year = "2013"
	}
	body, err := o.decision(ctx, action, p.connection,
		launchHeader, p.job.launch, "X-Mercury-Session", p.Session, "X-Mercury-Place", strconv.Itoa(p.PlaceID),
		"X-Mercury-Year", year, "X-Mercury-Account", p.Account, "X-Mercury-Username", p.Username)
	if err != nil {
		return err
	}
	if string(body) != "OK" {
		return errDenied
	}
	return nil
}

// The host callback cannot wait for the Site. Serialise its receipt with lease renewals and retry only this connection.
func (o *orbiter) confirmJoin(ctx context.Context, p *relayPeer) bool {
	for range 2 {
		err := o.authorise(ctx, p, "confirm")
		if err == nil {
			close(p.joined)
			return true
		}
		if errors.Is(err, errDenied) || ctx.Err() != nil {
			break
		}
	}
	return false
}

// An independent timer closes both sockets even when a Site request stalls.
func (o *orbiter) maintain(ctx context.Context, p *relayPeer) {
	timer := time.AfterFunc(leaseLimit, p.stop)
	defer timer.Stop()
	ticker := time.NewTicker(8 * time.Second)
	defer ticker.Stop()
	receipt := p.hostReceipt
	for {
		select {
		case <-ctx.Done():
			return
		case <-receipt:
			receipt = nil
			if !o.confirmJoin(ctx, p) || !timer.Reset(leaseLimit) {
				p.stop()
				return
			}
		case <-ticker.C:
			err := o.authorise(ctx, p, "renew")
			if errors.Is(err, errDenied) {
				p.stop()
				return
			}
			if err == nil && !timer.Reset(leaseLimit) {
				return
			}
		}
	}
}

func (p *relayPeer) replies() {
	defer p.stop()
	buffer := make([]byte, maxDatagram)
	for {
		n, err := p.udp.Read(buffer)
		if err != nil {
			return
		}
		p.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if p.ws.WriteMessage(websocket.BinaryMessage, buffer[:n]) != nil {
			return
		}
	}
}

func (p *relayPeer) run(r *udpRelay) {
	p.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if p.ws.WriteMessage(websocket.TextMessage, []byte(p.Session)) != nil {
		return
	}
	p.ws.SetReadLimit(maxDatagram)
	p.ws.SetReadDeadline(time.Now().Add(120 * time.Second))
	go p.replies()
	first := true
	for {
		kind, data, err := p.ws.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || len(data) == 0 {
			return
		}
		if first && p.job.studio {
			first = false
			if !r.prepareStudio(p) {
				return
			}
		}
		p.ws.SetReadDeadline(time.Now().Add(30 * time.Second))
		if _, err := p.udp.Write(data); err != nil {
			return
		}
	}
}

func (o *orbiter) relayRoute(w http.ResponseWriter, req *http.Request) {
	if req.TLS == nil || req.Header.Get("Origin") != "" {
		http.Error(w, "TLS required", 403)
		return
	}
	year := req.Header.Get("X-Mercury-Year")
	port, err := strconv.Atoi(req.Header.Get("X-Mercury-Port"))
	if (year != "2013" && year != "2016") || err != nil || port < 1 || port > 65535 {
		http.Error(w, "invalid relay request", 400)
		return
	}
	ip, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil || !o.joins.allow(ip) {
		http.Error(w, "busy", http.StatusTooManyRequests)
		return
	}
	select {
	case o.handshakes <- struct{}{}:
	default:
		http.Error(w, "busy", 503)
		return
	}
	release := sync.OnceFunc(func() { <-o.handshakes })
	defer release()

	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	ws, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ws.SetReadLimit(20)
	ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	kind, code, err := ws.ReadMessage()
	if err != nil || kind != websocket.TextMessage || !codePattern.Match(code) {
		return
	}

	var secret [16]byte
	rand.Read(secret[:])
	connection := hex.EncodeToString(secret[:])
	result, err := o.decision(req.Context(), "claim", connection, "X-Mercury-Code", string(code),
		"X-Mercury-Port", strconv.Itoa(port), "X-Mercury-Year", year, "X-Mercury-Mobile", req.Header.Get("X-Mercury-Mobile"))
	var who identity
	if err != nil || json.Unmarshal(result, &who) != nil || who.PlaceID < 1 || who.UserID < 1 ||
		!codePattern.MatchString(who.Session) || who.Username == "" || who.Account == "" {
		return
	}

	server, _ := o.gameserverByID(who.PlaceID)
	if server == nil || server.status() != Running || server.relay == nil {
		return
	}
	o.storeMu.Lock()
	job := o.stores[who.PlaceID]
	o.storeMu.Unlock()
	if job == nil || (job.studio && !job.admission.active()) || job.studio != (year == "2013") || job.ctx.Err() != nil {
		return
	}

	udp, err := net.DialUDP(proto, nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: idToPort(who.PlaceID)})
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(job.ctx)
	p := &relayPeer{identity: who, job: job, ip: ip, ws: ws, udp: udp, connection: connection, cancel: cancel, done: make(chan struct{})}
	// A claim already occupies a Site slot even if the relay's admission budget is exhausted.
	defer o.authorise(context.Background(), p, "close")
	defer p.stop()
	if !server.relay.register(p) {
		return
	}
	defer server.relay.remove(p)
	stop := context.AfterFunc(job.ctx, p.stop)
	defer stop()

	// Retry only this connection. A lost reply must never create a second owner.
	for attempt := range 2 {
		err = o.authorise(ctx, p, "admit")
		if err == nil {
			break
		}
		if attempt == 1 || errors.Is(err, errDenied) {
			return
		}
	}
	if !server.relay.activate(p) {
		return
	}
	release()
	// Receiving traffic is insufficient. The host must identify this peer before the claim expires.
	bindTimer := time.AfterFunc(120*time.Second, func() {
		server.relay.mu.Lock()
		defer server.relay.mu.Unlock()
		if !p.bound {
			p.stop()
		}
	})
	defer bindTimer.Stop()
	go o.maintain(ctx, p)
	p.run(server.relay)
}

func (o *orbiter) revokeRoute(w http.ResponseWriter, req *http.Request) {
	var notice struct {
		PlaceID                         int
		Session, Connection, LaunchHash string
	}
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 2048)).Decode(&notice) != nil ||
		notice.PlaceID < 1 || !codePattern.MatchString(notice.Session) || len(notice.Connection) != 32 || len(notice.LaunchHash) != 64 {
		http.Error(w, "invalid notice", 400)
		return
	}
	if server, _ := o.gameserverByID(notice.PlaceID); server != nil && server.relay != nil {
		r := server.relay
		r.mu.Lock()
		p := r.peers[notice.Session]
		if p != nil && p.connection == notice.Connection && fmt.Sprintf("%x", sha256.Sum256([]byte(p.job.launch))) == notice.LaunchHash {
			p.stop()
		}
		r.mu.Unlock()
	}
	w.WriteHeader(http.StatusNoContent)
}
