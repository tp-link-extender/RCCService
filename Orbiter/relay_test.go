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

func TestRelayCapsSessions(t *testing.T) {
	const id = 777002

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

	// roundTrip reports whether a new client gets its packet echoed through the relay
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

		client.SetDeadline(time.Now().Add(time.Second))
		client.Write([]byte("hi"))

		_, err = client.Read(make([]byte, 16))

		return err == nil
	}

	for i := range maxRelaySessions {
		if !roundTrip() {
			t.Fatalf("client %d was refused below the cap", i)
		}
	}

	if roundTrip() {
		t.Errorf("a client past the cap of %d still got a session", maxRelaySessions)
	}
}
