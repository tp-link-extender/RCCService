package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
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
