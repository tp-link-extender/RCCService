package main

import (
	"net"
	"testing"
	"time"
)

func TestCheckServerUpReportsBoundPorts(t *testing.T) {
	ln, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
	})
	if err != nil {
		t.Fatal(err)
	}

	port := ln.LocalAddr().(*net.UDPAddr).Port
	if !CheckServerUp(port) {
		t.Errorf("CheckServerUp(%d) = false while it is bound", port)
	}

	ln.Close()

	if CheckServerUp(port) {
		t.Errorf("CheckServerUp(%d) = true after it was freed", port)
	}
}

func TestRelayForwardsToGameserverAndBack(t *testing.T) {
	const id = 777001

	// a fake gameserver that echoes whatever it receives
	gs, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: idToPort(id),
	})
	if err != nil {
		t.Fatal(err)
	}

	defer gs.Close()

	go func() {
		buf := make([]byte, 2048)

		for {
			n, addr, err := gs.ReadFromUDP(buf)
			if err != nil {
				return
			}

			gs.WriteToUDP(buf[:n], addr)
		}
	}()

	relay, err := startRelay(id)
	if err != nil {
		t.Fatal(err)
	}

	defer relay.close()

	client, err := net.DialUDP("udp4", nil, &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: relay.port,
	})
	if err != nil {
		t.Fatal(err)
	}

	defer client.Close()

	buf := make([]byte, 2048)

	// the first packet opens a session, the second reuses it; the echo makes the round trip both ways
	for _, ping := range []string{"ping", "again"} {
		if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}

		if _, err := client.Write([]byte(ping)); err != nil {
			t.Fatal(err)
		}

		n, err := client.Read(buf)
		if err != nil {
			t.Fatalf("reading the relayed reply to %q: %v", ping, err)
		}

		if got := string(buf[:n]); got != ping {
			t.Errorf("relayed reply = %q, want the echo of %q", got, ping)
		}
	}

	// closing twice is safe
	relay.close()
}

func TestRelayLimitsRepliesBeforeSecondClientPacket(t *testing.T) {
	const id = 777005

	gs, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: idToPort(id),
	})
	if err != nil {
		t.Fatal(err)
	}

	defer gs.Close()

	go func() {
		buf := make([]byte, 2048)

		for {
			n, addr, err := gs.ReadFromUDP(buf)
			if err != nil {
				return
			}

			for range maxUnconfirmedReplies + 3 {
				gs.WriteToUDP(buf[:n], addr)
			}
		}
	}()

	relay, err := startRelay(id)
	if err != nil {
		t.Fatal(err)
	}

	defer relay.close()

	client, err := net.DialUDP("udp4", nil, &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: relay.port,
	})
	if err != nil {
		t.Fatal(err)
	}

	defer client.Close()

	client.Write([]byte("hi"))
	client.SetDeadline(time.Now().Add(500 * time.Millisecond))

	buf := make([]byte, 16)

	var replies int

	for {
		if _, err := client.Read(buf); err != nil {
			break
		}

		replies++
	}

	if replies != maxUnconfirmedReplies {
		t.Errorf("unconfirmed replies = %d, want %d", replies, maxUnconfirmedReplies)
	}
}

// relayLocalIP makes a unique 127/8 loopback source address for a test client
func relayLocalIP(i int) net.IP {
	return net.IPv4(127, byte(1+i/250), byte(1+i%250), 1)
}

func TestRelayEvictsOldestUnrepliedSessionWhenFull(t *testing.T) {
	const id = 777004

	gs, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: idToPort(id),
	})
	if err != nil {
		t.Fatal(err)
	}

	defer gs.Close()

	probes := make(chan struct{}, maxRelaySessions)

	go func() {
		buf := make([]byte, 2048)

		for {
			n, addr, err := gs.ReadFromUDP(buf)
			if err != nil {
				return
			}

			if string(buf[:n]) == "probe" {
				probes <- struct{}{}
				continue
			}

			gs.WriteToUDP(buf[:n], addr)
		}
	}()

	relay, err := startRelay(id)
	if err != nil {
		t.Fatal(err)
	}

	defer relay.close()

	for i := range maxRelaySessions {
		client, err := net.DialUDP("udp4", &net.UDPAddr{
			IP: relayLocalIP(i),
		}, &net.UDPAddr{
			IP: net.IPv4(127, 0, 0, 1),
			Port: relay.port,
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			client.Close()
		})

		if _, err := client.Write([]byte("probe")); err != nil {
			t.Fatal(err)
		}

		select {
		case <-probes:
		case <-time.After(2 * time.Second):
			t.Fatalf("probe %d did not reach the gameserver", i)
		}
	}

	// the full table has only unreplied sessions, so the next client evicts the oldest one
	fresh, err := net.DialUDP("udp4", &net.UDPAddr{
		IP: relayLocalIP(maxRelaySessions),
	}, &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: relay.port,
	})
	if err != nil {
		t.Fatal(err)
	}

	defer fresh.Close()

	fresh.SetDeadline(time.Now().Add(time.Second))
	fresh.Write([]byte("hi"))

	buf := make([]byte, 16)
	n, err := fresh.Read(buf)

	if err != nil || string(buf[:n]) != "hi" {
		t.Fatalf("new client after eviction = (%q, %v), want its echo", buf[:n], err)
	}
}

// startEchoGameserver starts a fake gameserver that echoes every datagram back to its sender
func startEchoGameserver(t *testing.T, id int) {
	t.Helper()

	gs, err := net.ListenUDP("udp4", &net.UDPAddr{
		IP: net.IPv4(127, 0, 0, 1),
		Port: idToPort(id),
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		gs.Close()
	})

	go func() {
		buf := make([]byte, 2048)

		for {
			n, addr, err := gs.ReadFromUDP(buf)
			if err != nil {
				return
			}

			gs.WriteToUDP(buf[:n], addr)
		}
	}()
}

func TestRelayCapsSessions(t *testing.T) {
	const id = 777002

	startEchoGameserver(t, id)

	relay, err := startRelay(id)
	if err != nil {
		t.Fatal(err)
	}

	defer relay.close()

	// roundTrip reports whether a new client gets its packet echoed through the relay
	roundTrip := func(localIP net.IP) bool {
		client, err := net.DialUDP("udp4", &net.UDPAddr{
			IP: localIP,
		}, &net.UDPAddr{
			IP: net.IPv4(127, 0, 0, 1),
			Port: relay.port,
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			client.Close()
		})
		client.SetDeadline(time.Now().Add(time.Second))
		client.Write([]byte("hi"))

		_, err = client.Read(make([]byte, 16))

		return err == nil
	}

	for i := range maxRelaySessions {
		if !roundTrip(relayLocalIP(i)) {
			t.Fatalf("client %d was refused below the cap", i)
		}
	}

	if roundTrip(relayLocalIP(maxRelaySessions)) {
		t.Errorf("a client past the cap of %d still got a session", maxRelaySessions)
	}
}

func TestRelayCapsSessionsPerIP(t *testing.T) {
	const id = 777003

	startEchoGameserver(t, id)

	relay, err := startRelay(id)
	if err != nil {
		t.Fatal(err)
	}

	defer relay.close()

	roundTrip := func() bool {
		client, err := net.DialUDP("udp4", nil, &net.UDPAddr{
			IP: net.IPv4(127, 0, 0, 1),
			Port: relay.port,
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			client.Close()
		})
		client.SetDeadline(time.Now().Add(500 * time.Millisecond))
		client.Write([]byte("hi"))

		_, err = client.Read(make([]byte, 16))

		return err == nil
	}

	for i := range maxSessionsPerIP {
		if !roundTrip() {
			t.Fatalf("client %d from one IP was refused below the per-IP cap", i)
		}
	}

	if roundTrip() {
		t.Errorf("a client past the per-IP cap of %d still got a session", maxSessionsPerIP)
	}
}
