package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

type testReadCloser struct {
	io.Reader

	closed bool
}

func TestNewSOAPRequest(t *testing.T) {
	const (
		port = 12345
		action = "http://roblox.com/OpenJobEx"
		body = "<OpenJobEx/>"
	)

	req, err := newSOAPRequest(port, action, body)
	if err != nil {
		t.Fatal(err)
	}

	if req.Method != http.MethodPost {
		t.Errorf("method = %q, want %q", req.Method, http.MethodPost)
	}

	if got := req.URL.String(); got != "http://localhost:12345" {
		t.Errorf("URL = %q, want %q", got, "http://localhost:12345")
	}

	if got := req.Header.Get("Content-Type"); got != "text/xml; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", got, "text/xml; charset=utf-8")
	}

	if got := req.Header.Get("SOAPAction"); got != action {
		t.Errorf("SOAPAction = %q, want %q", got, action)
	}

	gotBody, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}

	if string(gotBody) != body {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
}

func TestReadAndCloseBody(t *testing.T) {
	body := &testReadCloser{
		Reader: strings.NewReader("response body"),
	}

	got, err := readAndCloseBody(body)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "response body" {
		t.Errorf("body = %q, want %q", got, "response body")
	}

	if !body.closed {
		t.Error("body was not closed")
	}
}

// testInstance builds a pool instance holding n filler jobs
func testInstance(port int, kind string, alive bool, jobs int) *rccInstance {
	inst := &rccInstance{
		port: port,
		kind: kind,
		alive: alive,
		jobs: make(map[string]*job, jobs),
	}

	for i := range jobs {
		inst.jobs[fmt.Sprintf("filler-%d", i)] = &job{}
	}

	return inst
}

func TestAllocPortSkipsReservedAndInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer ln.Close()

	base := ln.Addr().(*net.TCPAddr).Port
	p := &pool{
		basePort: base,
		reserved: map[int]struct{}{},
	}

	// base is held by ln, so allocation must move past it and remember where it landed
	port, err := p.allocPort()
	if err != nil {
		t.Fatal(err)
	}

	if port <= base || port >= base+portWindow {
		t.Errorf("allocPort = %d, want a free port above the held %d", port, base)
	}

	if _, reserved := p.reserved[port]; !reserved {
		t.Errorf("allocPort did not reserve %d", port)
	}

	again, err := p.allocPort()
	if err != nil {
		t.Fatal(err)
	}

	if again == port {
		t.Errorf("allocPort handed out %d twice", port)
	}

	exhausted := &pool{
		basePort: base,
		reserved: make(map[int]struct{}, portWindow),
	}

	for port := base; port < base+portWindow; port++ {
		exhausted.reserved[port] = struct{}{}
	}

	if _, err := exhausted.allocPort(); err == nil || !strings.Contains(err.Error(), "no available ports") {
		t.Errorf("allocPort on a full window = %v, want no available ports", err)
	}
}

func TestPickInstance(t *testing.T) {
	busy := testInstance(1, "render", true, 2)
	free := testInstance(2, "render", true, 1)
	dead := testInstance(3, "render", false, 0)
	host := testInstance(4, "host", true, 0)
	p := &pool{
		maxJobs: 3,
		instances: []*rccInstance{busy, free, dead, host},
	}

	if got, ok := p.pickInstance("render"); !ok || got != free {
		t.Errorf("pickInstance(render) = %v, %v, want the live render instance with fewest jobs", got, ok)
	}

	if got, ok := p.pickInstance("host"); !ok || got != host {
		t.Errorf("pickInstance(host) = %v, %v, want the host instance", got, ok)
	}

	if _, ok := p.pickInstance("studio"); ok {
		t.Errorf("pickInstance(studio) found an instance")
	}

	full := &pool{
		maxJobs: 1,
		instances: []*rccInstance{
			testInstance(5, "render", true, 1),
			testInstance(6, "render", true, 1),
		},
	}

	if _, ok := full.pickInstance("render"); ok {
		t.Errorf("pickInstance found room in a full pool")
	}

	if n := free.countJobs(); n != 1 {
		t.Errorf("countJobs = %d, want 1", n)
	}
}

func TestPoolJobBookkeeping(t *testing.T) {
	newPool := func() (*pool, *rccInstance, *job, *job) {
		inst := testInstance(64989, "render", true, 0)
		p := &pool{
			jobs: map[string]*job{},
			reserved: map[int]struct{}{inst.port: {}},
			instances: []*rccInstance{inst},
		}

		render := &job{id: "render-job", kind: "render", instance: inst, stopRenew: make(chan struct{})}
		host := &job{id: "host-job", kind: "host", instance: inst, stopRenew: make(chan struct{})}

		p.jobs[render.id] = render
		p.jobs[host.id] = host
		inst.jobs[render.id] = render
		inst.jobs[host.id] = host

		return p, inst, render, host
	}

	t.Run("getJob and instanceOf", func(t *testing.T) {
		p, inst, render, _ := newPool()

		if p.getJob("render-job") != render {
			t.Errorf("getJob did not return the render job")
		}

		if p.getJob("missing") != nil {
			t.Errorf("getJob returned a job for an unknown id")
		}

		if p.instanceOf(render) != inst {
			t.Errorf("instanceOf did not return the job's instance")
		}
	})

	t.Run("removeJob keeps a newer job with the same id", func(t *testing.T) {
		p, _, render, _ := newPool()
		newer := &job{id: render.id, kind: "render"}

		p.jobs[render.id] = newer
		p.removeJob(render)

		if p.jobs[render.id] != newer {
			t.Errorf("removing the old job dropped its replacement")
		}

		p.removeJob(newer)

		if _, ok := p.jobs[render.id]; ok {
			t.Errorf("removing the current job left it registered")
		}
	})

	t.Run("freeRenderSlot frees render jobs only", func(t *testing.T) {
		p, inst, render, host := newPool()

		p.freeRenderSlot("missing")
		p.freeRenderSlot(host.id)

		if p.getJob(host.id) != host {
			t.Errorf("freeRenderSlot dropped a host job")
		}

		p.freeRenderSlot(render.id)

		if p.getJob(render.id) != nil {
			t.Errorf("freeRenderSlot left the render job in the pool")
		}

		if _, ok := inst.jobs[render.id]; ok {
			t.Errorf("freeRenderSlot left the render job on its instance")
		}
	})

	t.Run("release frees the port and forgets the instance", func(t *testing.T) {
		p, inst, _, _ := newPool()

		p.release(inst)

		if _, ok := p.reserved[inst.port]; ok {
			t.Errorf("release kept the instance's port reserved")
		}

		if len(p.instances) != 0 {
			t.Errorf("release kept the instance in the pool")
		}
	})
}

func TestStopRenewingIsOnce(t *testing.T) {
	j := &job{stopRenew: make(chan struct{})}

	j.stopRenewing()
	j.stopRenewing()

	select {
	case <-j.stopRenew:
	default:
		t.Error("stopRenewing did not close the channel")
	}
}

func TestIdleShutdownOnlyClosesEmptyHostInstances(t *testing.T) {
	p := &pool{}

	p.idleShutdown(nil)

	render := testInstance(1, "render", true, 0)
	p.idleShutdown(render)

	if !render.alive {
		t.Errorf("idleShutdown killed the always-on render instance")
	}

	busy := testInstance(2, "host", true, 1)
	p.idleShutdown(busy)

	if !busy.alive {
		t.Errorf("idleShutdown killed a host instance with jobs")
	}

	empty := testInstance(3, "host", true, 0)
	p.idleShutdown(empty)

	if empty.alive {
		t.Errorf("idleShutdown left an empty host instance alive")
	}
}

func TestKillMarksInstanceDead(t *testing.T) {
	t.Run("with a pid", func(t *testing.T) {
		inst := &rccInstance{port: 64989, pid: 424242, alive: true}

		inst.kill()

		if inst.alive {
			t.Errorf("kill left a pid-only instance alive")
		}
	})

	t.Run("with neither process nor pid", func(t *testing.T) {
		inst := &rccInstance{port: 64989, alive: true}

		inst.kill()

		if inst.alive {
			t.Errorf("kill left an untracked instance alive")
		}
	})

	t.Run("with a child process", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("sleep is not available on Windows")
		}

		cmd := exec.Command("sleep", "30")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}

		defer cmd.Wait()

		inst := &rccInstance{port: 64989, alive: true, child: cmd}
		inst.kill()

		if inst.alive {
			t.Errorf("kill left an instance with a child process alive")
		}
	})
}

func TestRCCArgv(t *testing.T) {
	argv := rccArgv(64989)
	joined := strings.Join(argv, " ")

	if !strings.Contains(joined, exePath) || !strings.Contains(joined, "-Console 64989") {
		t.Errorf("argv = %v, want the RCC exe with -Console 64989", argv)
	}

	if runtime.GOOS == "windows" {
		if len(argv) != 3 || argv[0] != exePath {
			t.Errorf("on Windows argv should start with the exe directly: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exePath {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}
}

func TestWaitForRCCResponds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	defer srv.Close()

	port := srv.Listener.Addr().(*net.TCPAddr).Port

	if err := waitForRCC(port); err != nil {
		t.Errorf("waitForRCC on a live port = %v", err)
	}
}

func (r *testReadCloser) Close() error {
	r.closed = true

	return nil
}
