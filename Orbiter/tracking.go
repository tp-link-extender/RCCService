package main

import (
	"fmt"
	"time"

	c "github.com/TwiN/go-color"
)

// trackRCCJob monitors a hosted RCC gameserver purely on engine pushes: "Ready" (which promotes the server to Running) and periodic "Heartbeat" pings. The port probe isn't used, since RCC's RakNet bindings aren't reliably checkable with test-bind sockets
func (*orbiter) trackRCCJob(s *gameserver, id int) {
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
			if !s.admission.active() {
				Log(c.InRed(fmt.Sprintf("[track] %d Studio opened without native admission, terminating", id)))
				s.stop()
				return
			}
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

		if !s.admission.active() || !CheckServerUp(port) {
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
			if s.cmd.ProcessState == nil {
				// Keep even a cancelled start visible to drains if the OS cannot confirm exit.
				s.stop()
				o.gsMu.Lock()
				o.servers[id] = s
				o.gsMu.Unlock()
				return
			}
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
	close(s.gone)
	o.removeServer(id, s)
}
