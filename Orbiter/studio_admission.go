package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Studio must register its native guard and check in through the signed host script.
type studioAdmission struct {
	ready       atomic.Bool
	hostChecked atomic.Bool
	frames      chan studioFrame
	// The relay lock protects the counters and recovery time.
	waiting, stalls int
	backoff         time.Time
	window          *studioTotals
}

func (a *studioAdmission) active() bool {
	return a != nil && a.hostChecked.Load() && a.ready.Load()
}

const studioAdmissionEnv = "MERCURY_STUDIO_ADMISSION"

// The Orbiter stages an exact, single-use identity on the hosted guard's authenticated connection.
// Only a grant acknowledgement allows the relay to forward the first datagram.
type studioFrame [49]byte

func (p *relayPeer) studioFrame(kind byte) studioFrame {
	var frame studioFrame
	frame[0] = kind
	binary.LittleEndian.PutUint16(frame[1:3], uint16(p.udp.LocalAddr().(*net.UDPAddr).Port))
	binary.LittleEndian.PutUint32(frame[3:7], uint32(p.UserID))
	frame[7] = byte(len(p.Username))
	copy(frame[8:29], p.Username)
	copy(frame[29:], p.Session)
	return frame
}

func (a *studioAdmission) enqueue(frame studioFrame) bool {
	select {
	case a.frames <- frame:
		return true
	default:
		return false
	}
}

type studioTotals struct {
	peak, busy, expired, admitted int
	maxWait                       time.Duration
}

// Caller holds r.mu. At most one aggregate log entry is scheduled per active window.
func (r *udpRelay) studioWindow(p *relayPeer) *studioTotals {
	a := &p.job.admission
	if a.window != nil {
		return a.window
	}
	a.window = &studioTotals{}
	place := p.PlaceID
	time.AfterFunc(30*time.Second, func() {
		r.mu.Lock()
		stats, pending := *a.window, a.waiting
		a.window = nil
		r.mu.Unlock()
		Log(fmt.Sprintf("[Studio] place=%d joins=%d timeouts=%d busy=%d pending=%d peak=%d maxWaitMs=%d", place, stats.admitted, stats.expired, stats.busy, pending, stats.peak, stats.maxWait.Milliseconds()))
	})
	return a.window
}

func (r *udpRelay) prepareStudio(p *relayPeer) bool {
	a := &p.job.admission
	r.mu.Lock()
	if !a.active() || r.closed || r.peers[p.Session] != p || !p.live() || p.pending || p.bound ||
		p.UserID > 0x7fffffff || len(p.Username) > 21 {
		r.mu.Unlock()
		return false
	}
	stats := r.studioWindow(p)
	start := time.Now()
	if a.waiting >= 16 || (start.Before(a.backoff) && a.waiting >= 2) {
		stats.busy++
		r.mu.Unlock()
		return false
	}
	p.studioReady = make(chan struct{}, 1)
	p.pending = true
	if !a.enqueue(p.studioFrame('+')) {
		p.pending = false
		stats.busy++
		r.mu.Unlock()
		return false
	}
	a.waiting++
	stats.peak = max(stats.peak, a.waiting)
	r.mu.Unlock()

	const timeout = 250 * time.Millisecond
	timer := time.NewTimer(time.Until(start.Add(timeout)))
	defer timer.Stop()
	var acknowledged bool
	select {
	case <-p.studioReady:
		acknowledged = true
	case <-p.done:
	case <-timer.C:
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	a.waiting--
	elapsed := time.Since(start)
	stats = r.studioWindow(p)
	stats.maxWait = max(stats.maxWait, elapsed)
	if r.closed || !a.active() || !p.live() || r.peers[p.Session] != p {
		return false
	}
	if !acknowledged || elapsed >= timeout {
		stats.expired++
		a.stalls++
		if a.stalls >= 4 {
			a.backoff = time.Now().Add(time.Second)
			a.stalls = 0
		}
		return false
	}
	a.stalls = 0
	a.backoff = time.Time{}
	p.staged = true
	return true
}

func (r *udpRelay) studioReceipt(job *storeJob, frame studioFrame) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.peers[string(frame[29:])]
	if r.closed || p == nil || p.job != job || !p.pending || !p.live() || !job.admission.active() || p.studioFrame(frame[0]) != frame {
		return
	}
	switch frame[0] {
	case 'R':
		select {
		case p.studioReady <- struct{}{}:
		default:
		}
	case 'Y':
		if !p.staged {
			return
		}
		r.studioWindow(p).admitted++
		p.pending = false
		p.bound = true
		close(p.hostReceipt)
	case 'N':
		p.stop()
	}
}

func (r *udpRelay) writeStudio(job *storeJob, conn net.Conn, done <-chan struct{}) {
	defer conn.Close()
	for {
		select {
		case <-done:
			return
		case frame := <-job.admission.frames:
			if frame[0] == '+' {
				r.mu.Lock()
				p := r.peers[string(frame[29:])]
				valid := p != nil && p.job == job && p.pending && p.live() && p.studioFrame('+') == frame
				r.mu.Unlock()
				if !valid {
					continue
				}
			}
			if _, err := conn.Write(frame[:]); err != nil {
				return
			}
		}
	}
}

func (r *udpRelay) serveStudio(job *storeJob, conn net.Conn, nonce string) {
	defer conn.Close()
	cancel := context.AfterFunc(job.ctx, func() { conn.Close() })
	defer cancel()
	var hello [36]byte
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(conn, hello[:]); err != nil || subtle.ConstantTimeCompare(hello[:], []byte("MJ03"+nonce)) != 1 {
		return
	}
	conn.SetReadDeadline(time.Time{})
	done := make(chan struct{})
	defer close(done)
	job.admission.frames = make(chan studioFrame, 2*maxRelaySessions)
	go r.writeStudio(job, conn, done)
	job.admission.ready.Store(true)
	defer r.close()
	defer job.admission.ready.Store(false)
	for {
		var frame studioFrame
		if _, err := io.ReadFull(conn, frame[:]); err != nil {
			return
		}
		r.studioReceipt(job, frame)
	}
}

// Only the child receives the nonce, independently of the loopback credential used by the signed host script.
func (r *udpRelay) startStudioAdmission(job *storeJob) (string, error) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return "", err
	}
	var secret [16]byte
	rand.Read(secret[:])
	nonce := hex.EncodeToString(secret[:])
	value := fmt.Sprintf("%d:%s", listener.Addr().(*net.TCPAddr).Port, nonce)
	go func() {
		defer listener.Close()
		cancel := context.AfterFunc(job.ctx, func() { listener.Close() })
		defer cancel()
		listener.SetDeadline(time.Now().Add(studioStartTimeout))
		conn, err := listener.AcceptTCP()
		if err == nil {
			listener.Close()
			r.serveStudio(job, conn, nonce)
		}
	}()
	return value, nil
}

// A missing or incompatible Mariner must leave the network closed, including on a direct Studio launch.
func (o *orbiter) studioAdmissionReady(w http.ResponseWriter, req *http.Request) {
	_, job, ok := o.hostJob(w, req)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if job == nil || !job.studio || !job.admission.ready.Load() || job.ctx.Err() != nil {
		io.WriteString(w, "NO")
		return
	}
	job.admission.hostChecked.Store(true)
	io.WriteString(w, "OK")
}
