package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

func TestRelayRejectsCleartextAndBrowserOrigin(t *testing.T) {
	o := testOrbiter(t)
	for _, test := range []struct {
		url, origin string
		status      int
	}{
		{"http://localhost/relay", "", 403},
		{"https://localhost/relay", "https://example.org", 403},
		{"https://localhost/relay", "", 400},
	} {
		req := httptest.NewRequest("GET", test.url, nil)
		req.Header.Set("Origin", test.origin)
		w := httptest.NewRecorder()
		o.relayRoute(w, req)
		if w.Code != test.status {
			t.Errorf("got status %d, want %d", w.Code, test.status)
		}
	}
}

type testStudio struct {
	net.Conn
	relay   *udpRelay
	mu      sync.Mutex
	grants  map[int]studioFrame
	hold    atomic.Bool
	delayed chan studioFrame
}

func (s *testStudio) worker() {
	for {
		var frame studioFrame
		if _, err := io.ReadFull(s.Conn, frame[:]); err != nil {
			return
		}
		port := int(binary.LittleEndian.Uint16(frame[1:3]))
		if frame[0] == '-' {
			s.mu.Lock()
			frame[0] = '+'
			if s.grants[port] == frame {
				delete(s.grants, port)
			}
			s.mu.Unlock()
			continue
		}
		if s.hold.Load() && binary.LittleEndian.Uint32(frame[3:7]) >= 10 {
			s.delayed <- frame
			continue
		}
		s.mu.Lock()
		s.grants[port] = frame
		s.mu.Unlock()
		frame[0] = 'R'
		if _, err := s.Write(frame[:]); err != nil {
			return
		}
	}
}

func (s *testStudio) join(t *testing.T, port, user int, name, reference string) bool {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	frame, ok := s.grants[port]
	if !ok || int(binary.LittleEndian.Uint32(frame[3:7])) != user || string(frame[8:8+frame[7]]) != name || string(frame[29:]) != reference {
		return false
	}
	delete(s.grants, port)
	frame[0] = 'Y'
	if _, err := s.Write(frame[:]); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		s.relay.mu.Lock()
		p := s.relay.peers[reference]
		bound := p != nil && p.bound
		s.relay.mu.Unlock()
		if bound {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("guard receipt was not processed")
	return false
}

func connectStudio(t *testing.T, o *orbiter, id int, relay *udpRelay, job *storeJob) *testStudio {
	t.Helper()
	path := "/studio/" + job.token + "/admission-ready?placeId=" + strconv.Itoa(id)
	host := o.loopbackMux()
	expectAnswer(t, serveBody(host, "POST", path, "", "x"), 200, "NO")
	value, err := relay.startStudioAdmission(job)
	if err != nil {
		t.Fatal(err)
	}
	port, nonce, _ := strings.Cut(value, ":")
	conn, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.WriteString(conn, "MJ03"+nonce); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(2 * time.Second); !job.admission.ready.Load() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if job.admission.active() {
		t.Fatal("the host script has not checked admission yet")
	}
	expectAnswer(t, serveBody(host, "POST", path, "", "x"), 200, "OK")
	if !job.admission.active() {
		t.Fatal("the host and Mariner should both be ready")
	}
	s := &testStudio{Conn: conn, relay: relay, grants: make(map[int]studioFrame), delayed: make(chan studioFrame, maxRelaySessions)}
	go s.worker()
	return s
}

func TestStudioAdmissionLifetime(t *testing.T) {
	o := testOrbiter(t)
	const id = 918013
	relay, _ := startRelay(id)
	defer relay.close()
	job := o.startStore(id, true)
	defer job.cancel()
	conn := connectStudio(t, o, id, relay, job)
	path := "/studio/" + job.token + "/admission-ready?placeId="
	expectAnswer(t, serveBody(o.loopbackMux(), "POST", path+"1", "", "x"), 404, "404 page not found\n")
	conn.Close()
	for end := time.Now().Add(time.Second); job.admission.active() && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	expectAnswer(t, serveBody(o.loopbackMux(), "POST", path+strconv.Itoa(id), "", "x"), 200, "NO")
}

func TestStudioAdmissionRejectsIncorrectLaunch(t *testing.T) {
	o := testOrbiter(t)
	job := o.startStore(7, true)
	defer job.cancel()
	relay, _ := startRelay(7)
	defer relay.close()
	orbiterEnd, studioEnd := net.Pipe()
	defer studioEnd.Close()
	done := make(chan struct{})
	go func() {
		relay.serveStudio(job, orbiterEnd, strings.Repeat("a", 32))
		close(done)
	}()
	if _, err := io.WriteString(studioEnd, "MJ03"+strings.Repeat("b", 32)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("an incorrect launch was accepted")
	}
	if job.admission.ready.Load() {
		t.Fatal("unverified Mariner marked ready")
	}
}

func TestRelayAdmission(t *testing.T) {
	for _, year := range []string{"2013", "2016"} {
		run := func(t *testing.T, banned bool) {
			const id = 777001
			const session = "aaaaaaaaaaaaaaaaaaaa"
			const code = "bbbbbbbbbbbbbbbbbbbb"
			o := testOrbiter(t)
			studio := year == "2013"
			job := o.startStore(id, studio)
			defer job.cancel()
			token, err := o.issuePingToken(hostPingKey(id))
			if err != nil {
				t.Fatal(err)
			}
			engine := engineRCC
			if studio {
				engine = engineStudio
			}
			relay, err := startRelay(id)
			if err != nil {
				t.Fatal(err)
			}
			defer relay.close()
			var mariner *testStudio
			if studio {
				mariner = connectStudio(t, o, id, relay, job)
				defer mariner.Close()
			}
			server := newGameserver(id, engine, relay)
			o.registerServer(id, server)
			server.setStatus(Running)

			backend, err := net.ListenUDP(proto, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: idToPort(id)})
			if err != nil {
				t.Fatal(err)
			}
			defer backend.Close()
			released := make(chan string, 2)
			var confirmations atomic.Int32
			acknowledge := make(chan struct{})
			var acknowledged atomic.Bool
			var calls atomic.Int32
			var connection atomic.Value
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/persistence/profileLoad" {
					if !acknowledged.Load() || r.Header.Get("X-Mercury-Player-Ticket") != session {
						t.Error("profile opened before the Site confirmed this player")
					}
					io.WriteString(w, "<Table></Table>")
					return
				}
				if r.Method != "POST" || r.URL.String() != "/api/game/validatejoin" || r.Header.Get("Authorization") != "Bearer "+testKey ||
					r.Header.Get("X-Mercury-Year") != year {
					t.Error("unexpected request")
					w.WriteHeader(403)
					return
				}
				current := r.Header.Get("X-Mercury-Connection")
				if r.Header.Get("X-Mercury-Action") == "claim" {
					if r.Header.Get("X-Mercury-Mobile") != "0" || r.Header.Get("X-Mercury-Code") != code || r.Header.Get("X-Mercury-Port") != "30123" {
						t.Error("claim fields")
					}
					connection.Store(current)
					fmt.Fprintf(w, `{"account":"alice","username":"Alice","userId":42,"placeId":%d,"session":"%s"}`, id, session)
					return
				}
				if connection.Load() != current || job.launch != r.Header.Get(launchHeader) || r.Header.Get("X-Mercury-Session") != session {
					t.Error("wrong owner")
				}
				if r.Header.Get("X-Mercury-Action") == "close" {
					released <- current
				}
				if r.Header.Get("X-Mercury-Action") == "confirm" {
					if confirmations.Add(1) == 1 {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					select {
					case <-acknowledge:
						// A ban can commit after host approval even if the immediate removal notice is delayed.
						if banned {
							w.WriteHeader(http.StatusForbidden)
							return
						}
						acknowledged.Store(true)
					case <-r.Context().Done():
						return
					}
				}
				if r.Header.Get("X-Mercury-Action") == "admit" && calls.Add(1) == 1 {
					// Simulate an unavailable reply to the first commit.
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				io.WriteString(w, "OK")
			}))
			defer site.Close()
			o.cfg.SiteURL = site.URL
			public := httptest.NewTLSServer(o.publicMux())
			defer public.Close()
			dialer := websocket.Dialer{TLSClientConfig: public.Client().Transport.(*http.Transport).TLSClientConfig}
			headers := http.Header{}
			headers.Set("X-Mercury-Year", year)
			headers.Set("X-Mercury-Mobile", "0")
			headers.Set("X-Mercury-Port", "30123")
			// Deny an already claimed connection before admit, then check that the Site receives close.
			relay.mu.Lock()
			relay.joins = joinBudget{last: time.Now().Add(time.Minute)}
			relay.mu.Unlock()
			denied, _, err := dialer.Dial("wss"+strings.TrimPrefix(public.URL, "https")+"/relay", headers)
			if err != nil {
				t.Fatal(err)
			}
			defer denied.Close()
			denied.SetReadDeadline(time.Now().Add(3 * time.Second))
			if err := denied.WriteMessage(websocket.TextMessage, []byte(code)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := denied.ReadMessage(); err == nil {
				t.Fatal("busy relay accepted connection")
			}
			select {
			case owner := <-released:
				if owner != connection.Load() || calls.Load() != 0 {
					t.Fatal("wrong claim released")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Site slot not released on overload")
			}
			relay.mu.Lock()
			relay.joins = joinBudget{last: time.Now().Add(-time.Second)}
			relay.mu.Unlock()
			client, _, err := dialer.Dial("wss"+strings.TrimPrefix(public.URL, "https")+"/relay", headers)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			client.SetReadDeadline(time.Now().Add(5 * time.Second))
			if err := client.WriteMessage(websocket.TextMessage, []byte(code)); err != nil {
				t.Fatal(err)
			}
			kind, reply, err := client.ReadMessage()
			if err != nil || kind != websocket.TextMessage || string(reply) != session || calls.Load() != 2 {
				t.Fatalf("admission response %q, %v", reply, err)
			}
			if err := client.WriteMessage(websocket.BinaryMessage, []byte("hello")); err != nil {
				t.Fatal(err)
			}
			backend.SetReadDeadline(time.Now().Add(3 * time.Second))
			var buf [64]byte
			n, addr, err := backend.ReadFromUDP(buf[:])
			if err != nil || string(buf[:n]) != "hello" {
				t.Fatalf("backend %v", err)
			}
			if _, err = backend.WriteToUDP([]byte("reply"), addr); err != nil {
				t.Fatal(err)
			}
			kind, reply, err = client.ReadMessage()
			if err != nil || kind != websocket.BinaryMessage || string(reply) != "reply" {
				t.Fatalf("reply %v", err)
			}

			validate := "/validatejoin/" + strconv.Itoa(id) + "/" + token + "?"
			check := "/checkplayers/" + strconv.Itoa(id) + "/" + token
			if studio {
				base := "/studio/" + job.token + "/"
				check = base + "checkplayers?placeId=" + strconv.Itoa(id)
			}
			host := o.loopbackMux()
			if confirmations.Load() != 0 {
				t.Fatal("relay traffic alone recorded a visit")
			}
			reference := session
			bind := func(port, user int) string {
				if studio {
					if mariner.join(t, port, user, "Alice", reference) {
						return "OK " + reference
					}
					return "NO"
				}
				path := validate + fmt.Sprintf("username=Alice&port=%d&userId=%d", port, user)
				return serveBody(host, "POST", path, "", "x").Body.String()
			}
			if studio {
				reference = code
				if bind(addr.Port, 42) != "NO" {
					t.Fatal("a different session was bound")
				}
				reference = session
			}
			if bind(addr.Port, 12) != "NO" || bind(0, 42) != "NO" || bind(addr.Port, 42) != "OK "+session || bind(addr.Port, 42) != "NO" {
				t.Fatal("host binding")
			}
			if !studio {
				if confirmations.Load() != 0 {
					t.Fatal("binding an RCC peer without a receipt recorded a visit")
				}
				confirm := validate + fmt.Sprintf("username=Alice&port=%d&userId=42&action=confirm", addr.Port)
				expectAnswer(t, serveBody(host, "POST", confirm, "", session), http.StatusOK, "OK")
			}
			loaded := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				path := profileTestRoot(job) + "/persistence/profile?placeId=777001&userId=42&ticket=" + session + "&sequence=0"
				loaded <- serveBody(host, "GET", path, "", "")
			}()
			select {
			case <-loaded:
				t.Fatal("profile load did not wait for confirmation")
			case acknowledge <- struct{}{}:
			case <-time.After(2 * time.Second):
				t.Fatal("missing host confirmation retry")
			}
			wantStatus := http.StatusOK
			if banned {
				wantStatus = http.StatusForbidden
			}
			select {
			case response := <-loaded:
				if response.Code != wantStatus || confirmations.Load() != 2 {
					t.Fatalf("profile status %d after %d confirmations", response.Code, confirmations.Load())
				}
			case <-time.After(2 * time.Second):
				t.Fatal("profile load remained blocked after confirmation")
			}
			notice := func(launch string) {
				body := fmt.Sprintf(`{"session":"%s","placeId":%d,"launchHash":"%x","connection":"%s"}`, session, id, sha256.Sum256([]byte(launch)), connection.Load())
				expectAnswer(t, serveBody(o.privateMux(), "POST", "/revoke", testKey, body), 204, "")
			}
			if !banned {
				notice("previous")
				expectAnswer(t, serveBody(host, "POST", check, "", ticketArray(session)), 200, "OK")
				notice(job.launch)
			}
			expectAnswer(t, serveBody(host, "POST", check, "", ticketArray(session)), 200, "OK\n"+session)
			if _, _, err := client.ReadMessage(); err == nil {
				t.Fatal("relay remained open")
			} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatal("relay disconnect timed out")
			}
		}
		t.Run(year, func(t *testing.T) { run(t, false) })
		t.Run(year+"-banned-during-confirmation", func(t *testing.T) { run(t, true) })
	}
}

// Exercise the same TLS clients and UDP backend against each host's admission protocol.
func testAdmissionTimeout(t *testing.T, year string, count int) {
	t.Helper()
	const id = 918014
	o := testOrbiter(t)
	job := o.startStore(id, year == "2013")
	defer job.cancel()
	relay, _ := startRelay(id)
	defer relay.close()
	engine := engineRCC
	var studio *testStudio
	if job.studio {
		engine = engineStudio
		studio = connectStudio(t, o, id, relay, job)
		defer studio.Close()
	}
	token, err := o.issuePingToken(hostPingKey(id))
	if err != nil {
		t.Fatal(err)
	}
	host := o.loopbackMux()
	server := newGameserver(id, engine, relay)
	o.registerServer(id, server)
	server.setStatus(Running)

	backend, err := net.ListenUDP(proto, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: idToPort(id)})
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Mercury-Action") == "claim" {
			user, _ := strconv.Atoi(r.Header.Get("X-Mercury-Code"))
			fmt.Fprintf(w, `{"account":"player%d","username":"Player%d","userId":%d,"placeId":%d,"session":"%020d"}`, user, user, user, id, user+100)
			return
		}
		if r.Header.Get("X-Mercury-Action") == "confirm" {
			user, _ := strconv.Atoi(strings.TrimPrefix(r.Header.Get("X-Mercury-Account"), "player"))
			if user >= 10 {
				t.Error("timed-out host approval recorded a visit")
			}
		}
		io.WriteString(w, "OK")
	}))
	defer site.Close()
	o.cfg.SiteURL = site.URL
	public := httptest.NewTLSServer(o.publicMux())
	defer public.Close()
	dialer := websocket.Dialer{TLSClientConfig: public.Client().Transport.(*http.Transport).TLSClientConfig}
	type player struct {
		ws            *websocket.Conn
		id            int
		port          int
		name, session string
	}
	exchange := func(p *player) {
		t.Helper()
		if err := p.ws.WriteMessage(websocket.BinaryMessage, []byte(p.name)); err != nil {
			t.Fatal(err)
		}
		backend.SetDeadline(time.Now().Add(3 * time.Second))
		var buf [64]byte
		n, addr, err := backend.ReadFromUDP(buf[:])
		if err != nil || string(buf[:n]) != p.name || (p.port != 0 && p.port != addr.Port) {
			t.Fatalf("unexpected UDP traffic for %s: %v", p.name, err)
		}
		p.port = addr.Port
		if _, err := backend.WriteToUDP(buf[:n], addr); err != nil {
			t.Fatal(err)
		}
		p.ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		kind, reply, err := p.ws.ReadMessage()
		if err != nil || kind != websocket.BinaryMessage || string(reply) != p.name {
			t.Fatalf("relay traffic for %s failed: %v", p.name, err)
		}
	}
	open := func(user int) *player {
		t.Helper()
		headers := http.Header{}
		headers.Set("X-Mercury-Year", year)
		headers.Set("X-Mercury-Port", strconv.Itoa(30000+user))
		ws, _, err := dialer.Dial("wss"+strings.TrimPrefix(public.URL, "https")+"/relay", headers)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.Close() })
		ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := ws.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf("%020d", user))); err != nil {
			t.Fatal(err)
		}
		_, ref, err := ws.ReadMessage()
		if err != nil || string(ref) != fmt.Sprintf("%020d", user+100) {
			t.Fatalf("missing session for player %d: %v", user, err)
		}
		p := &player{ws: ws, id: user, name: fmt.Sprintf("Player%d", user), session: string(ref)}
		if studio == nil || user < 10 {
			exchange(p)
		}
		return p
	}
	validate := func(p *player, action, body, want string) {
		t.Helper()
		path := fmt.Sprintf("/validatejoin/%d/%s?port=%d&userId=%d&username=%s%s", id, token, p.port, p.id, p.name, action)
		expectAnswer(t, serveBody(host, "POST", path, "", body), http.StatusOK, want)
	}
	join := func(p *player) {
		t.Helper()
		if studio != nil {
			if !studio.join(t, p.port, p.id, p.name, p.session) {
				t.Fatalf("could not admit %s", p.name)
			}
			return
		}
		validate(p, "", "x", "OK "+p.session)
		validate(p, "&action=confirm", p.session, "OK")
		validate(p, "&action=confirm", p.session, "NO")
	}

	existing := open(1)
	join(existing)
	// Open the test clients first so the unacknowledged decisions overlap.
	group := make([]*player, count)
	for i := range group {
		group[i] = open(10 + i)
	}
	start := time.Now()
	var delayed []studioFrame
	if studio != nil {
		studio.hold.Store(true)
	}
	for _, slow := range group {
		if studio != nil {
			if err := slow.ws.WriteMessage(websocket.BinaryMessage, []byte(slow.name)); err != nil {
				t.Fatal(err)
			}
			select {
			case frame := <-studio.delayed:
				slow.port = int(binary.LittleEndian.Uint16(frame[1:3]))
				delayed = append(delayed, frame)
			case <-time.After(time.Second):
				t.Fatal("no grant to hold")
			}
		} else {
			validate(slow, "", "x", "OK "+slow.session)
		}
	}
	slow := group[0]
	if studio != nil {
		if studio.join(t, slow.port, slow.id, slow.name, slow.session) {
			t.Fatal("a pending decision was used twice")
		}
	} else {
		validate(slow, "", "x", "NO")
		validate(slow, "&action=confirm", existing.session, "NO")
		validate(existing, "&action=confirm", slow.session, "NO")
		validate(slow, "&action=confirm", slow.session+"x", "NO")
	}
	during := open(3)
	join(during)
	exchange(existing)
	relay.mu.Lock()
	waiting := 0
	for _, slow := range group {
		p := relay.peers[slow.session]
		if p != nil && p.live() && (p.pending || p.rccReceipt != nil) {
			waiting++
		}
	}
	relay.mu.Unlock()
	if waiting != count {
		t.Fatalf("only %d of %d decisions were pending together", waiting, count)
	}
	for _, slow := range group {
		slow.ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, _, err := slow.ws.ReadMessage(); err == nil {
			t.Fatal("timed-out relay remained open")
		} else if e, ok := err.(net.Error); ok && e.Timeout() {
			t.Fatal("the player socket did not close before the test deadline")
		}
	}
	t.Logf("%d overlapping checks expired in %s", count, time.Since(start).Round(time.Millisecond))
	// The failed connections must release their slots even if their clients never send a receipt.
	deadline := time.Now().Add(time.Second)
	for {
		relay.mu.Lock()
		left := len(relay.peers)
		relay.mu.Unlock()
		if left == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d relay slots still occupied, expected only the 2 admitted players", left)
		}
		time.Sleep(time.Millisecond)
	}
	if (job.studio && !job.admission.active()) || server.status() != Running {
		t.Fatal("a validation timeout stopped the host")
	}
	exchange(existing)
	exchange(during)
	after := open(4)
	if studio != nil {
		for _, frame := range delayed {
			for _, kind := range []byte{'R', 'Y'} {
				frame[0] = kind
				if _, err := studio.Write(frame[:]); err != nil {
					t.Fatal(err)
				}
			}
		}
	} else {
		validate(slow, "&action=confirm", slow.session, "NO")
	}
	join(after)
	exchange(after)
}

func TestStudioAdmissionTimeoutIsIsolated(t *testing.T) {
	testAdmissionTimeout(t, "2013", 1)
}

func TestRCCAdmissionTimeoutIsIsolated(t *testing.T) {
	testAdmissionTimeout(t, "2016", 1)
}

func TestStudioAdmissionOverlappingTimeouts(t *testing.T) {
	testAdmissionTimeout(t, "2013", 12)
}

func TestRCCAdmissionOverlappingTimeouts(t *testing.T) {
	testAdmissionTimeout(t, "2016", 12)
}

// The batch uses the same authenticated host route. Invalid entries cannot move another entry's result.
func TestRCCAdmissionBatch(t *testing.T) {
	const id = 918021
	o := testOrbiter(t)
	job := o.startStore(id, false)
	defer job.cancel()
	relay, _ := startRelay(id)
	defer relay.close()
	s := newGameserver(id, engineRCC, relay)
	o.registerServer(id, s)
	s.setStatus(Running)
	token, err := o.issuePingToken(hostPingKey(id))
	if err != nil {
		t.Fatal(err)
	}
	host := o.loopbackMux()
	path := fmt.Sprintf("/validatejoin/%d/%s?action=", id, token)
	udp, err := net.ListenUDP(proto, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	ref := "abcdefghijklmnopqrst"
	p := &relayPeer{identity: identity{Session: ref, UserID: 42, Username: "Alice"}, udp: udp, job: job, ready: true, done: make(chan struct{})}
	if !relay.register(p) {
		t.Fatal("register peer")
	}
	defer func() {
		relay.mu.Lock()
		if p.rccReceipt != nil {
			p.rccReceipt.Stop()
		}
		delete(relay.peers, ref)
		relay.mu.Unlock()
	}()
	line := fmt.Sprintf("%d 42 Alice", udp.LocalAddr().(*net.UDPAddr).Port)
	expectAnswer(t, serveBody(host, "POST", path+"batch", "", strings.Repeat("x\n", 256)+line), 200, "NO")
	expectAnswer(t, serveBody(host, "POST", path+"batch", "", strings.Repeat("x", maxRelaySessions*128+1)), 200, "NO")
	var zipped bytes.Buffer
	z := gzip.NewWriter(&zipped)
	io.WriteString(z, strings.Repeat("1 2 Wrong\n", 70)+line+"\n"+line+"\n"+line+" extra")
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	expectAnswer(t, serveBody(host, "POST", path+"batch", "", zipped.String()), 200, "OK\n71 "+ref)
	expectAnswer(t, serveBody(host, "POST", path+"batch", "", line), 200, "OK")
	expectAnswer(t, serveBody(host, "POST", path+"receipts", "", line+" "+strings.Repeat("b", 20)), 200, "OK")
	if p.rccReceipt == nil {
		t.Fatal("unrelated receipt confirmed the peer")
	}
	expectAnswer(t, serveBody(host, "POST", path+"receipts", "", line+" "+ref), 200, "OK")
	if p.rccReceipt != nil {
		t.Fatal("receipt did not clear timer")
	}
	select {
	case <-p.hostReceipt:
	default:
		t.Fatal("grouped receipt did not signal the Site confirmation")
	}
}

func TestRelayAdmissionBudgets(t *testing.T) {
	at := time.Now()
	var b joinBudget
	for range 32 {
		if !b.allow(at, 32, 16) {
			t.Fatal("rejected normal burst")
		}
	}
	if b.allow(at, 32, 16) || b.allow(at.Add(60*time.Millisecond), 32, 16) || !b.allow(at.Add(63*time.Millisecond), 32, 16) {
		t.Fatal("job budget did not enforce the limit or refill")
	}
	o := testOrbiter(t)
	for range 20 {
		if !o.joins.allow("192.0.2.1") {
			t.Fatal("rejected normal source burst")
		}
	}
	req := httptest.NewRequest("GET", "https://localhost/relay", nil)
	req.RemoteAddr = "192.0.2.1:1234"
	req.Header.Set("X-Mercury-Year", "2013")
	req.Header.Set("X-Mercury-Port", "1234")
	w := httptest.NewRecorder()
	o.relayRoute(w, req)
	if w.Code != http.StatusTooManyRequests || !o.joins.allow("192.0.2.2") {
		t.Fatal("budget must be isolated by address")
	}
	old := o.joins.buckets["192.0.2.1"]
	old.last = old.last.Add(-time.Second)
	o.joins.buckets["192.0.2.1"] = old
	if !o.joins.allow("192.0.2.1") {
		t.Fatal("source did not recover")
	}
}

// Advance the local clock while the guard is silent. No game traffic or client network timing is involved.
func TestStudioAdmissionCapacityAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := testOrbiter(t)
		job := o.startStore(19, true)
		defer job.cancel()
		a := &job.admission
		a.frames = make(chan studioFrame, 32)
		a.ready.Store(true)
		a.hostChecked.Store(true)
		r, _ := startRelay(19)
		add := func(id int) *relayPeer {
			udp, err := net.ListenUDP(proto, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { udp.Close() })
			p := &relayPeer{identity: identity{Session: fmt.Sprintf("%020d", id), UserID: id, Username: "Alice", PlaceID: 19}, ip: fmt.Sprint(id), job: job, udp: udp, ready: true, done: make(chan struct{})}
			if !r.register(p) {
				t.Fatal("register test peer")
			}
			return p
		}
		results := make(chan bool, 16)
		start := func(p *relayPeer) { go func() { results <- r.prepareStudio(p) }() }
		for i := range 16 {
			start(add(i + 1))
		}
		synctest.Wait()
		if a.waiting != 16 || r.prepareStudio(add(17)) || len(a.frames) != 16 {
			t.Fatal("Studio failed to cap preparations")
		}
		time.Sleep(251 * time.Millisecond)
		for range 16 {
			if <-results {
				t.Fatal("unacknowledged grant succeeded")
			}
		}
		if a.waiting != 0 || !a.backoff.After(time.Now()) {
			t.Fatal("missing temporary backoff")
		}
		one, two := add(18), add(19)
		start(one)
		start(two)
		synctest.Wait()
		if a.waiting != 2 || r.prepareStudio(add(20)) {
			t.Fatal("backoff admitted too many peers")
		}
		r.studioReceipt(job, one.studioFrame('Y'))
		if one.bound {
			t.Fatal("premature consumption accepted")
		}
		r.studioReceipt(job, one.studioFrame('R'))
		if !<-results || !a.backoff.IsZero() {
			t.Fatal("a timely grant did not restore capacity")
		}
		r.studioReceipt(job, one.studioFrame('Y'))
		if !one.bound {
			t.Fatal("recovered grant did not bind")
		}
		time.Sleep(251 * time.Millisecond)
		if <-results {
			t.Fatal("a different peer inherited the approval")
		}
	})
}
