package main

import (
	"net"
	"testing"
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
