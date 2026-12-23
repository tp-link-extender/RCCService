package main

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
)

type (
	// udpRelay forwards one game's UDP traffic from its public port to the gameserver on 127.0.0.1
	udpRelay struct {
		port int
		conn *net.UDPConn
		stop sync.Once
		logMu sync.Mutex
		logNext time.Time
		logSuppressed int
	}

	// udpSession is one client's path to the gameserver
	udpSession struct {
		client *net.UDPAddr
		clientIP string
		gs *net.UDPConn
		created time.Time // immutable, for evicting the oldest unreplied session
		last time.Time // guarded by mu, written by both directions of the relay
		clientPackets int // guarded by mu
		serverReplies int // guarded by mu
		mu sync.Mutex
	}
)

const (
	proto = "udp4"
	idleTimeout = 35 * time.Second

	// a game's relay listens at its gameserver's port plus this offset
	proxyOffset = 25000

	// relayBufferSize is the largest UDP datagram
	relayBufferSize = 65535

	// maxRelaySessions caps the clients one relay serves at once. Each costs a socket and a goroutine, and UDP source addresses can be spoofed, so without a cap a flood of fake clients could run the machine out of sockets
	maxRelaySessions = 256

	// maxSessionsPerIP caps one source address's share of a relay's session table, so one host can't fill it
	maxSessionsPerIP = 16

	// maxUnconfirmedReplies caps how many gameserver replies reach a client before it has sent a second packet, so a spoofed one-packet source can't be used for unbounded reflection while the RakNet handshake's first reply still gets through
	maxUnconfirmedReplies = 4

	// relaySessionLogEvery rate-limits per-session relay logs, so a spoofed client flood can't fill the log
	relaySessionLogEvery = time.Second
)

// idToPort is the port a gameserver listens on for its place
func idToPort(id int) int {
	return 10000 + id%proxyOffset
}

// logSession emits a per-session relay log line at most once per interval, appending how many similar lines were suppressed
func (r *udpRelay) logSession(txt string) {
	r.logMu.Lock()

	now := time.Now()
	if now.Before(r.logNext) {
		r.logSuppressed++
		r.logMu.Unlock()

		return
	}

	suppressed := r.logSuppressed
	r.logSuppressed = 0
	r.logNext = now.Add(relaySessionLogEvery)

	r.logMu.Unlock()

	if suppressed > 0 {
		txt = fmt.Sprintf("%s (%d similar relay messages suppressed)", txt, suppressed)
	}

	Log(txt)
}

// close shuts the relay down. Closing its socket ends the loop and every session under it
func (r *udpRelay) close() {
	r.stop.Do(func() {
		if r.conn != nil {
			r.conn.Close()
		}

		Log(c.InYellow(fmt.Sprintf("[relay:%d] stopped", r.port)))
	})
}

func (s *udpSession) lastSeen() time.Time {
	s.mu.Lock()

	defer s.mu.Unlock()

	return s.last
}

func (s *udpSession) touch() {
	s.mu.Lock()

	s.last = time.Now()

	s.mu.Unlock()
}

// recordClientPacket counts a client datagram, marking a client that has sent more than the initial spoofable packet as confirmed
func (s *udpSession) recordClientPacket() {
	s.mu.Lock()

	s.clientPackets++
	s.last = time.Now()

	s.mu.Unlock()
}

// allowReply reports whether a gameserver reply may be forwarded, limiting replies before the client has sent a second packet
func (s *udpSession) allowReply() bool {
	s.mu.Lock()

	defer s.mu.Unlock()

	if s.clientPackets > 1 {
		return true
	}

	if s.serverReplies >= maxUnconfirmedReplies {
		return false
	}

	s.serverReplies++

	return true
}

// hasServerReply reports whether any gameserver reply has been forwarded for the session
func (s *udpSession) hasServerReply() bool {
	s.mu.Lock()

	defer s.mu.Unlock()

	return s.serverReplies > 0
}

// relayToClient forwards a gameserver's replies to the client until the gameserver side closes
func (r *udpRelay) relayToClient(key string, s *udpSession) {
	b := make([]byte, relayBufferSize)

	for {
		n, err := s.gs.Read(b)
		if err != nil {
			r.logSession(c.InYellow(fmt.Sprintf("[relay:%d] gameserver connection closed for client %s: %v", r.port, key, err)))
			return
		}

		if !s.allowReply() {
			continue
		}

		// the relay's own socket is the one that talks to the client, so it's still open here unless the whole relay has closed
		if _, err := r.conn.WriteToUDP(b[:n], s.client); err != nil {
			r.logSession(c.InRed(fmt.Sprintf("[relay:%d] failed to forward to client %s: %v", r.port, s.client.String(), err)))
			return
		}

		s.touch()
	}
}

// run relays packets until the socket closes
func (r *udpRelay) run() {
	gsPort := r.port - proxyOffset
	sessions := make(map[string]*udpSession)

	var mu sync.Mutex

	deleteSession := func(key string, s *udpSession) {
		mu.Lock()

		// only remove the session this call owns, as a newer one may have replaced it
		if sessions[key] == s {
			delete(sessions, key)
		}
		mu.Unlock()
	}

	// idle sessions are culled until the socket closes
	done := make(chan struct{})
	ticker := time.NewTicker(10 * time.Second)

	defer close(done)
	defer ticker.Stop()

	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
			}

			cutoff := time.Now().Add(-idleTimeout)

			mu.Lock()
			for k, s := range sessions {
				if s.lastSeen().After(cutoff) {
					continue
				}

				r.logSession(c.InYellow(fmt.Sprintf("[relay:%d] timing out session %s", r.port, k)))
				s.gs.Close()
				delete(sessions, k)
			}
			mu.Unlock()
		}
	}()

	buf := make([]byte, relayBufferSize)

	for {
		n, clientAddr, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) {
				Log(c.InRed(fmt.Sprintf("[relay:%d] read error: %v", r.port, err)))
			}
			break
		}

		// only IPv4 clients are allowed (:c)
		if clientAddr.IP.To4() == nil {
			continue
		}

		key := clientAddr.String()
		clientIP := clientAddr.IP.To4().String()

		mu.Lock()

		s, exists := sessions[key]
		if !exists {
			var (
				ipSessions int
				oldestKey string
				oldest *udpSession
			)

			for k, existing := range sessions {
				if existing.clientIP == clientIP {
					ipSessions++
				}

				if existing.hasServerReply() {
					continue
				}

				if oldest == nil || existing.created.Before(oldest.created) {
					oldestKey, oldest = k, existing
				}
			}

			if ipSessions >= maxSessionsPerIP {
				mu.Unlock()
				continue
			}

			if len(sessions) >= maxRelaySessions {
				if oldest == nil {
					mu.Unlock()
					continue
				}

				oldest.gs.Close()
				delete(sessions, oldestKey)
			}

			gsAddr := &net.UDPAddr{
				IP: net.ParseIP("127.0.0.1"),
				Port: gsPort,
			}

			gsConn, err := net.DialUDP(proto, nil, gsAddr)
			if err != nil {
				mu.Unlock()
				r.logSession(c.InRed(fmt.Sprintf("[relay:%d] failed to dial gameserver %s: %v", r.port, gsAddr.String(), err)))
				continue
			}

			now := time.Now()
			s = &udpSession{
				client: &net.UDPAddr{
					IP: clientAddr.IP.To4(),
					Port: clientAddr.Port,
				},
				clientIP: clientIP,
				gs: gsConn,
				created: now,
				last: now,
				clientPackets: 1,
			}
			sessions[key] = s

			mu.Unlock()
			r.logSession(c.InBlue(fmt.Sprintf("[relay:%d] new client session %s -> 127.0.0.1:%d", r.port, key, gsPort)))

			go func() {
				r.relayToClient(key, s)
				s.gs.Close()
				deleteSession(key, s)
			}()
		} else {
			mu.Unlock()
			s.recordClientPacket()
		}

		// forward client's packet to gameserver
		if _, err := s.gs.Write(buf[:n]); err != nil {
			r.logSession(c.InRed(fmt.Sprintf("[relay:%d] failed to send to gameserver for client %s: %v", r.port, key, err)))
			s.gs.Close()
			deleteSession(key, s)

			continue
		}

		s.touch()
	}

	// the socket closed: end every session
	mu.Lock()
	for k, s := range sessions {
		r.logSession(c.InYellow(fmt.Sprintf("[relay:%d] closing session %s", r.port, k)))
		s.gs.Close()
		delete(sessions, k)
	}
	mu.Unlock()
}

// startRelay binds the relay for a place's gameserver
func startRelay(id int) (*udpRelay, error) {
	r := &udpRelay{
		port: idToPort(id) + proxyOffset,
	}

	conn, err := net.ListenUDP(proto, &net.UDPAddr{
		IP: net.IPv4zero,
		Port: r.port,
	})
	if err != nil {
		return nil, fmt.Errorf("bind relay port %d: %w", r.port, err)
	}

	r.conn = conn

	go r.run()

	Log(c.InGreen(fmt.Sprintf("[relay:%d] listener started", r.port)))

	return r, nil
}
