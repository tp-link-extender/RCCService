package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const closeReply = `<soap:Envelope xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/"><soap:Body><ns1:CloseJobResponse xmlns:ns1="http://roblox.com/"/></soap:Body></soap:Envelope>`

func TestDrainWaitsForPendingHostAndCloseReply(t *testing.T) {
	opening := make(chan struct{})
	closing := make(chan struct{})
	resume := make(chan struct{})
	finish := make(chan struct{})
	releaseOpen := sync.OnceFunc(func() { close(resume) })
	releaseClose := sync.OnceFunc(func() { close(finish) })
	o := testOrbiter(t)
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		switch call.action {
		case "http://roblox.com/OpenJobEx":
			close(opening)
			<-resume
			w.Write([]byte("ok"))
		case "http://roblox.com/CloseJob":
			close(closing)
			<-finish
			w.Write([]byte(closeReply))
		}
	})
	inst.kind = "host"
	o.pool = p
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(serveLoadscript))
	}))
	defer site.Close()
	o.cfg.SiteURL = site.URL
	defer releaseOpen()
	defer releaseClose()

	mux := o.privateMux()
	const path = "/gameserver/24006"
	started := make(chan int, 1)
	go func() { started <- serve(mux, "PUT", path, testKey).Code }()
	select {
	case <-opening:
	case code := <-started:
		t.Fatalf("start returned %d before opening", code)
	case <-time.After(3 * time.Second):
		t.Fatal("engine never started")
	}

	drained := make(chan int, 1)
	go func() { drained <- serve(mux, "DELETE", path+"/drain", testKey).Code }()
	waitFor(t, "drain reservation", func() bool {
		o.gsMu.Lock()
		defer o.gsMu.Unlock()
		return o.draining[24006]
	})
	if claimed, err := o.reserveStart(24006); claimed || err == nil {
		t.Fatal("a second start was allowed during shutdown")
	}

	releaseOpen()
	select {
	case <-closing:
	case <-time.After(3 * time.Second):
		t.Fatal("pending job did not close")
	}
	select {
	case code := <-drained:
		t.Fatalf("drain returned %d before the engine replied", code)
	default:
	}

	releaseClose()
	if code := <-drained; code != http.StatusNoContent {
		t.Fatalf("verified drain returned %d", code)
	}
	if code := <-started; code != http.StatusConflict {
		t.Fatalf("cancelled start returned %d", code)
	}
}

func TestDrainRequiresConfirmedRCCShutdownEvenOnRetry(t *testing.T) {
	var ack atomic.Bool
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, _ soapCall) {
		if !ack.Load() {
			w.Write([]byte("<SOAP-ENV:Fault/>"))
			return
		}
		w.Write([]byte(closeReply))
	})
	inst.kind = "host"
	addTestJob(p, inst, "host", "42")
	addTestJob(p, inst, "host", "other")
	o := testOrbiter(t)
	o.pool = p
	server := newGameserver(42, engineRCC, {})
	server.stopFn = func() error { return p.CloseJob("host", "42") }
	o.registerServer(42, server)
	go o.track(server, 42)
	mux := o.privateMux()
	drain := func() int { return serve(mux, "DELETE", "/gameserver/42/drain", testKey).Code }
	if drain() == http.StatusNoContent {
		t.Fatal("accepted a failed CloseJob")
	}
	waitFor(t, "server removal", func() bool {
		s, _ := o.gameserverByID(42)
		return s == nil
	})
	if drain() == http.StatusNoContent {
		t.Fatal("forgot the failed shutdown after the tracker exited")
	}
	ack.Store(true)
	if code := drain(); code != http.StatusNoContent {
		t.Fatalf("retry after successful CloseJob returned %d", code)
	}
	if p.getJob("host", "other") == nil {
		t.Fatal("another game on the same instance was affected")
	}
}

func TestDrainWaitsForStudioExitAndHonoursCancellation(t *testing.T) {
	o := testOrbiter(t)
	server := newGameserver(3, engineStudio, {})
	o.registerServer(3, server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- o.drain(ctx, 3) }()
	<-server.done
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted shutdown before process exit: %v", err)
	}
	close(server.gone)
	if err := o.drain(t.Context(), 3); err != nil {
		t.Fatal(err)
	}
}

func TestDrainRejectsEngineErrors(t *testing.T) {
	o := testOrbiter(t)
	server := newGameserver(4, engineStudio, {})
	server.stopFn = func() error { return errors.New("failed to stop") }
	o.registerServer(4, server)
	if err := o.drain(t.Context(), 4); err == nil {
		t.Fatal("shutdown error ignored")
	}
}

func TestDrainIdleServer(t *testing.T) {
	if code := serve(testOrbiter(t).privateMux(), "DELETE", "/gameserver/42/drain", testKey).Code; code != http.StatusNoContent {
		t.Fatalf("idle drain returned %d", code)
	}
}

func TestDrainReapsStudioChild(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := childExec(self)
	cmd.Env = append(cmd.Env, fakeEngineEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	o := testOrbiter(t)
	s := newGameserver(24007, engineStudio, {})
	s.cmd = cmd
	o.registerServer(s.id, s)
	go o.track(s, s.id)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := o.drain(ctx, s.id); err != nil {
		t.Fatal(err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("drain returned before Studio was reaped")
	}
}

func TestDrainRejectsInvalidAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		code int
		body string
	}{
		{http.StatusInternalServerError, closeReply},
		{http.StatusOK, "ok"},
		{http.StatusOK, "<Envelope><Body><Fault/></Body></Envelope>"},
	} {
		p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, _ soapCall) {
			w.WriteHeader(tc.code)
			w.Write([]byte(tc.body))
		})
		inst.kind = "host"
		addTestJob(p, inst, "host", "42")
		if err := p.CloseJob("host", "42"); err == nil {
			t.Fatalf("accepted %d %q", tc.code, tc.body)
		}
	}
}
