package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type (
	// soapCall is one request the fake RCC received
	soapCall struct {
		action, body string
	}

	testReadCloser struct {
		io.Reader

		closed bool
	}
)

func TestCheckSystemDLLs(t *testing.T) {
	writeDLL := func(t *testing.T, root, dir string, content []byte) {
		t.Helper()

		path := filepath.Join(root, dir, "d3dx9_43.dll")

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, content, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("missing everywhere", func(t *testing.T) {
		if err := checkSystemDLLs(rccSystemDLLs, t.TempDir()); err == nil || !strings.Contains(err.Error(), "d3dx9_43.dll") {
			t.Errorf("checkSystemDLLs over an empty root = %v, want a refusal naming d3dx9_43.dll", err)
		}
	})
	t.Run("found in SysWOW64", func(t *testing.T) {
		root := t.TempDir()

		writeDLL(t, root, "SysWOW64", []byte{'M', 'Z'})

		if err := checkSystemDLLs(rccSystemDLLs, root); err != nil {
			t.Errorf("checkSystemDLLs with the DLL in SysWOW64 = %v, want nil", err)
		}
	})
	t.Run("a placeholder does not count", func(t *testing.T) {
		root := t.TempDir()

		writeDLL(t, root, "System32", []byte("placeholder\n"))

		if err := checkSystemDLLs(rccSystemDLLs, root); err == nil {
			t.Errorf("checkSystemDLLs accepted a placeholder file as d3dx9_43.dll")
		}
	})
}

func TestFindRCCExe(t *testing.T) {
	writeExe := func(t *testing.T, path string) {
		t.Helper()

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}

		for _, dll := range rccDLLs {
			if err := os.WriteFile(filepath.Join(filepath.Dir(path), dll), []byte{'M', 'Z'}, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("prefers the working directory", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeExe(t, exePathHere)
		writeExe(t, filepath.Join("..", "RCCService", "RCCService.exe"))

		if got, err := findRCCExe(); err != nil || got != exePathHere {
			t.Errorf("findRCCExe = %q, %v, want %q", got, err, exePathHere)
		}
	})
	t.Run("falls back to the parent directory", func(t *testing.T) {
		outer := t.TempDir()

		writeExe(t, filepath.Join(outer, "RCCService", "RCCService.exe"))

		inner := filepath.Join(outer, "Orbiter")

		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}

		t.Chdir(inner)

		if got, err := findRCCExe(); err != nil || got != exePathParent {
			t.Errorf("findRCCExe = %q, %v, want %q", got, err, exePathParent)
		}
	})
	t.Run("refuses when a DLL is missing", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeExe(t, exePathHere)

		for _, dll := range []string{"fmod.dll", "VMProtectSDK32.dll"} {
			if err := os.Remove(filepath.Join("RCCService", dll)); err != nil {
				t.Fatal(err)
			}
		}

		got, err := findRCCExe()
		if err == nil {
			t.Fatalf("findRCCExe = %q, want a missing-DLL refusal", got)
		}

		// both missing DLLs are named in one refusal, beside the executable they belong to
		for _, want := range []string{"fmod.dll", "VMProtectSDK32.dll", exePathHere} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %s", err, want)
			}
		}
	})
	t.Run("refuses a file that is not a DLL", func(t *testing.T) {
		t.Chdir(t.TempDir())
		writeExe(t, exePathHere)

		if err := os.WriteFile(filepath.Join("RCCService", "fmod.dll"), []byte("placeholder\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		if _, err := findRCCExe(); err == nil || !strings.Contains(err.Error(), "not a valid DLL") {
			t.Errorf("findRCCExe error = %v, want a not-a-valid-DLL refusal", err)
		}
	})
	t.Run("refuses when neither exists", func(t *testing.T) {
		t.Chdir(t.TempDir())

		got, err := findRCCExe()
		if err == nil {
			t.Fatalf("findRCCExe = %q, want a not-found error", got)
		}

		for _, path := range []string{exePathHere, exePathParent} {
			if !strings.Contains(err.Error(), path) {
				t.Errorf("error %q does not name %s", err, path)
			}
		}
	})
}

func TestKillMarksInstanceDead(t *testing.T) {
	t.Run("with a pid", func(t *testing.T) {
		inst := &rccInstance{
			port: 64989,
			alive: true,
			pid: 424242,
		}

		inst.kill()

		if inst.alive {
			t.Errorf("kill left a pid-only instance alive")
		}
	})
	t.Run("with neither process nor pid", func(t *testing.T) {
		inst := &rccInstance{
			port: 64989,
			alive: true,
		}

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

		inst := &rccInstance{
			port: 64989,
			alive: true,
			child: cmd,
		}

		inst.kill()

		if inst.alive {
			t.Errorf("kill left an instance with a child process alive")
		}
	})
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

func TestParsePidOutput(t *testing.T) {
	// no output yet is a process that has not appeared, not a failed lookup
	for _, out := range []string{"", "  \n"} {
		if pid, err := parsePidOutput([]byte(out)); pid != 0 || err != nil {
			t.Errorf("parsePidOutput(%q) = %d, %v, want 0, nil", out, pid, err)
		}
	}

	if pid, err := parsePidOutput([]byte("1234\n")); pid != 1234 || err != nil {
		t.Errorf("parsePidOutput(single pid) = %d, %v, want 1234, nil", pid, err)
	}

	if pid, err := parsePidOutput([]byte("1234\n5678\n")); pid != 1234 || err != nil {
		t.Errorf("parsePidOutput(several pids) = %d, %v, want the first, 1234, nil", pid, err)
	}

	if _, err := parsePidOutput([]byte("not-a-pid")); err == nil {
		t.Errorf("parsePidOutput(garbage) succeeded, want an error")
	}
}

func TestRCCArgv(t *testing.T) {
	argv := rccArgv(exePathParent, 64989)

	if joined := strings.Join(argv, " "); !strings.Contains(joined, exePathParent) || !strings.Contains(joined, "-Console 64989") {
		t.Errorf("argv = %v, want the RCC exe with -Console 64989", argv)
	}

	if runtime.GOOS == "windows" {
		if len(argv) != 3 || argv[0] != exePathParent {
			t.Errorf("on Windows argv should start with the exe directly: %v", argv)
		}
	} else if len(argv) != 4 || argv[0] != "wine" || argv[1] != exePathParent {
		t.Errorf("off Windows argv should be prefixed with wine: %v", argv)
	}
}

func TestReadAndCloseBody(t *testing.T) {
	body := &testReadCloser{
		Reader: strings.NewReader("response body"),
	}

	got, err := readAndCloseBody(body, int64(len("response body")))
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "response body" {
		t.Errorf("body = %q, want %q", got, "response body")
	}

	if !body.closed {
		t.Error("body was not closed")
	}

	big := &testReadCloser{
		Reader: strings.NewReader("response body"),
	}
	if _, err := readAndCloseBody(big, 4); err == nil || !big.closed {
		t.Errorf("an oversized body was accepted (err %v) or left open", err)
	}
}

func TestSpawnRefusesAMissingExecutable(t *testing.T) {
	// a scratch directory has no RCCService beside it or above it
	t.Chdir(t.TempDir())

	if _, err := findRCCExe(); err == nil {
		t.Skip("an RCCService executable is reachable from the scratch directory")
	}

	p := &pool{
		jobs: map[string]*job{},
		reserved: map[int]struct{}{},
	}

	if inst, err := p.spawn("render", nil); inst != nil || err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("spawn = %v, %v, want an immediate not-found refusal", inst, err)
	}

	if len(p.instances) != 0 || len(p.reserved) != 0 {
		t.Errorf("a refused spawn still registered an instance or reserved a port")
	}

	// startup surfaces the same problem at once, instead of timing out on a process that will never start
	if err := p.start(); err == nil || !strings.Contains(err.Error(), "spawn initial RCCService instance") {
		t.Errorf("start error = %v, want the spawn refusal wrapped", err)
	}
}

func TestStopRenewingIsOnce(t *testing.T) {
	j := &job{
		stopRenew: make(chan struct{}),
	}

	j.stopRenewing()
	j.stopRenewing()

	select {
	case <-j.stopRenew:
	default:
		t.Error("stopRenewing did not close the channel")
	}
}

// testInstance builds a pool instance holding n filler jobs
func testInstance(port int, kind string, alive bool, jobs int) *rccInstance {
	inst := &rccInstance{
		port: port,
		kind: kind,
		jobs: make(map[string]*job, jobs),
		alive: alive,
	}

	for i := range jobs {
		inst.jobs[fmt.Sprintf("filler-%d", i)] = &job{}
	}

	return inst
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

func TestPickInstance(t *testing.T) {
	busy := testInstance(1, "render", true, 2)
	free := testInstance(2, "render", true, 1)
	dead := testInstance(3, "render", false, 0)
	host := testInstance(4, "host", true, 0)
	p := &pool{
		maxJobs: 3,
		instances: []*rccInstance{busy, free, dead, host},
	}

	if got, ok := p.pickInstance(&job{
		id: "r",
		kind: "render",
	}); !ok || got != free {
		t.Errorf("pickInstance(render) = %v, %v, want the live render instance with fewest jobs", got, ok)
	}

	if got, ok := p.pickInstance(&job{
		id: "h",
		kind: "host",
	}); !ok || got != host {
		t.Errorf("pickInstance(host) = %v, %v, want the host instance", got, ok)
	}

	if _, ok := p.pickInstance(&job{
		id: "s",
		kind: "studio",
	}); ok {
		t.Errorf("pickInstance(studio) found an instance")
	}

	full := &pool{
		maxJobs: 1,
		instances: []*rccInstance{testInstance(5, "render", true, 1), testInstance(6, "render", true, 1)},
	}

	if _, ok := full.pickInstance(&job{
		id: "r",
		kind: "render",
	}); ok {
		t.Errorf("pickInstance found room in a full pool")
	}

	// the picked render instance holds the new job, and the host instance its own
	if n := len(free.jobs); n != 2 {
		t.Errorf("free holds %d jobs, want 2 once the picked job took its slot", n)
	}
}

func TestPickInstanceNeverOverfills(t *testing.T) {
	inst := testInstance(1, "render", true, 0)
	p := &pool{
		maxJobs: 3,
		instances: []*rccInstance{inst},
	}

	var (
		wg sync.WaitGroup
		placed atomic.Int32
	)

	for i := range 50 {
		wg.Go(func() {
			if _, ok := p.pickInstance(&job{
				id: strconv.Itoa(i),
				kind: "render",
			}); ok {
				placed.Add(1)
			}
		})
	}

	wg.Wait()

	if n := placed.Load(); n != 3 || len(inst.jobs) != 3 {
		t.Errorf("placed %d jobs, instance holds %d, want 3 and 3", n, len(inst.jobs))
	}
}

func TestPoolJobBookkeeping(t *testing.T) {
	newPool := func() (*pool, *rccInstance, *job, *job) {
		inst := testInstance(64989, "render", true, 0)
		host := &job{
			id: "host-job",
			kind: "host",
			instance: inst,
			stopRenew: make(chan struct{}),
		}
		p := &pool{
			jobs: map[string]*job{},
			instances: []*rccInstance{inst},
			reserved: map[int]struct{}{inst.port: {}},
		}
		render := &job{
			id: "render-job",
			kind: "render",
			instance: inst,
			stopRenew: make(chan struct{}),
		}
		p.jobs[jobKey(render.kind, render.id)] = render
		p.jobs[jobKey(host.kind, host.id)] = host
		inst.jobs[render.id] = render
		inst.jobs[host.id] = host

		return p, inst, render, host
	}

	t.Run("getJob and instanceOf", func(t *testing.T) {
		p, inst, render, _ := newPool()
		if p.getJob("render", "render-job") != render {
			t.Errorf("getJob did not return the render job")
		}

		if p.getJob("render", "missing") != nil {
			t.Errorf("getJob returned a job for an unknown id")
		}

		if p.instanceOf(render) != inst {
			t.Errorf("instanceOf did not return the job's instance")
		}
	})
	t.Run("removeJob keeps a newer job with the same id", func(t *testing.T) {
		p, _, render, _ := newPool()
		newer := &job{
			id: render.id,
			kind: "render",
		}
		p.jobs[jobKey(render.kind, render.id)] = newer

		p.removeJob(render)

		if p.jobs[jobKey(render.kind, render.id)] != newer {
			t.Errorf("removing the old job dropped its replacement")
		}

		p.removeJob(newer)

		if _, ok := p.jobs[jobKey(render.kind, render.id)]; ok {
			t.Errorf("removing the current job left it registered")
		}
	})
	t.Run("freeRenderSlot frees render jobs only", func(t *testing.T) {
		p, inst, render, host := newPool()

		p.freeRenderSlot("missing")
		p.freeRenderSlot(host.id)

		if p.getJob("host", host.id) != host {
			t.Errorf("freeRenderSlot dropped a host job")
		}

		p.freeRenderSlot(render.id)

		if p.getJob("render", render.id) != nil {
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

func TestPoolJobIDsDoNotCollideAcrossKinds(t *testing.T) {
	renderInst := testInstance(64989, "render", true, 0)
	hostInst := testInstance(64990, "host", true, 0)
	host := &job{
		id: "42",
		kind: "host",
		instance: hostInst,
		stopRenew: make(chan struct{}),
	}
	p := &pool{
		maxJobs: 3,
		jobs: map[string]*job{},
		instances: []*rccInstance{renderInst, hostInst},
		reserved: map[int]struct{}{64989: {}, 64990: {}},
	}
	render := &job{
		id: "42",
		kind: "render",
		instance: renderInst,
		stopRenew: make(chan struct{}),
	}
	p.jobs[jobKey("render", "42")] = render
	p.jobs[jobKey("host", "42")] = host
	renderInst.jobs["42"] = render
	hostInst.jobs["42"] = host

	if p.getJob("render", "42") != render {
		t.Errorf("getJob did not find the render job")
	}

	if p.getJob("host", "42") != host {
		t.Errorf("getJob did not find the host job with the same numeric id")
	}

	p.freeRenderSlot("42")

	if p.getJob("render", "42") != nil {
		t.Errorf("freeRenderSlot left the render job in the pool")
	}

	if p.getJob("host", "42") != host || hostInst.jobs["42"] != host {
		t.Errorf("freeing render id 42 dropped host job 42")
	}
}

func TestPoolShutdownKillsChildInstances(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix sleep child process")
	}

	cmd := exec.Command("sleep", "30")

	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}

	done := make(chan error, 1)

	go func() {
		done <- cmd.Wait()
	}()

	inst := testInstance(64989, "render", true, 0)
	inst.child = cmd
	p := &pool{
		jobs: map[string]*job{},
		instances: []*rccInstance{inst},
		reserved: map[int]struct{}{64989: {}},
		stop: make(chan struct{}),
	}

	p.shutdown()
	p.shutdown()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown left the child process running")
	}

	if inst.alive {
		t.Errorf("shutdown left the instance alive")
	}
}

func (r *testReadCloser) Close() error {
	r.closed = true

	return nil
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

func TestWaitForRCCResponds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	defer srv.Close()

	inst := testInstance(srv.Listener.Addr().(*net.TCPAddr).Port, "render", true, 0)

	if err := (&pool{}).waitForRCC(inst, nil); err != nil {
		t.Errorf("waitForRCC on a live port = %v", err)
	}
}

// testPoolWithRCC builds a pool whose one started instance listens on a real port, answering through respond
func testPoolWithRCC(t *testing.T, respond func(w http.ResponseWriter, call soapCall)) (*pool, *rccInstance) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)

			respond(w, soapCall{
				action: r.Header.Get("SOAPAction"),
				body: string(body),
			})
		}),
	}

	go srv.Serve(ln) //nolint:errcheck // closed by cleanup

	t.Cleanup(func() {
		srv.Close()
	})

	inst := testInstance(ln.Addr().(*net.TCPAddr).Port, "render", true, 0)
	inst.started = true
	p := &pool{
		maxJobs: 3,
		expiration: "300",
		client: &http.Client{
			Timeout: 5 * time.Second,
		},
		jobs: map[string]*job{},
		instances: []*rccInstance{inst},
		reserved: map[int]struct{}{inst.port: {}},
	}

	return p, inst
}

func TestCloseJobFaultStillFreesSlot(t *testing.T) {
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		w.Write([]byte("<SOAP-ENV:Fault/>"))
	})
	inst.kind = "host"
	j := &job{
		id: "h1",
		kind: "host",
		instance: inst,
		stopRenew: make(chan struct{}),
	}
	p.jobs[jobKey(j.kind, j.id)] = j
	inst.jobs[j.id] = j

	p.CloseJob("host", "h1")

	if p.getJob("host", "h1") != nil {
		t.Errorf("a faulted close left the job in the pool")
	}

	if _, ok := inst.jobs["h1"]; ok {
		t.Errorf("a faulted close left the job on its instance")
	}
}

func TestCloseJobSendsCloseAndFreesSlot(t *testing.T) {
	var (
		mu sync.Mutex
		calls []soapCall
	)

	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		mu.Lock()

		calls = append(calls, call)

		mu.Unlock()
		w.Write([]byte("ok"))
	})
	inst.kind = "host"
	j := &job{
		id: "h1",
		kind: "host",
		instance: inst,
		stopRenew: make(chan struct{}),
	}
	p.jobs[jobKey(j.kind, j.id)] = j
	inst.jobs[j.id] = j

	p.CloseJob("host", "missing")
	mu.Lock()
	if len(calls) != 0 {
		t.Fatalf("closing an unknown job sent %d requests", len(calls))
	}
	mu.Unlock()
	p.CloseJob("host", "h1")
	mu.Lock()

	defer mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("fake RCC got %d requests, want the one close", len(calls))
	}

	if calls[0].action != "http://roblox.com/CloseJob" {
		t.Errorf("SOAPAction = %q, want CloseJob", calls[0].action)
	}

	if !strings.Contains(calls[0].body, "<ns1:jobID>h1</ns1:jobID>") {
		t.Errorf("close body does not carry the job id:\n%s", calls[0].body)
	}

	if strings.Contains(calls[0].body, "CloseJobEx") {
		t.Errorf("close body still names CloseJobEx:\n%s", calls[0].body)
	}

	if p.getJob("host", "h1") != nil {
		t.Errorf("close left the job in the pool")
	}

	// CloseJob's idleShutdown closes the now-empty host instance
	if inst.alive {
		t.Errorf("close did not shut the now-empty host instance down")
	}
}

func TestSubmitFaultUndoesJob(t *testing.T) {
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		w.Write([]byte("<SOAP-ENV:Fault><faultstring>no</faultstring></SOAP-ENV:Fault>"))
	})

	if err := p.Submit("job1", "render", "<soap/>"); err == nil || !strings.Contains(err.Error(), "RCCService returned a SOAP fault") {
		t.Fatalf("submit error = %v, want a SOAP fault error", err)
	}

	if p.getJob("render", "job1") != nil {
		t.Errorf("a faulted submit left the job in the pool")
	}

	if len(inst.jobs) != 0 {
		t.Errorf("a faulted submit left the job on its instance")
	}
}

func TestSubmitRegistersJobOnInstance(t *testing.T) {
	var (
		mu sync.Mutex
		calls []soapCall
	)

	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		mu.Lock()

		calls = append(calls, call)

		mu.Unlock()
		w.Write([]byte("ok"))
	})

	if err := p.Submit("job1", "render", "<soap/>"); err != nil {
		t.Fatal(err)
	}

	j := p.getJob("render", "job1")
	if j == nil || j.kind != "render" {
		t.Fatalf("job = %v, want the submitted render job registered", j)
	}

	if inst.jobs["job1"] != j {
		t.Errorf("job was not placed on its instance")
	}

	mu.Lock()

	defer mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("fake RCC got %d requests, want 1", len(calls))
	}

	if calls[0].action != "http://roblox.com/OpenJobEx" {
		t.Errorf("SOAPAction = %q, want OpenJobEx", calls[0].action)
	}

	if calls[0].body != "<soap/>" {
		t.Errorf("body = %q, want the submitted soap", calls[0].body)
	}

	if err := p.Submit("job1", "render", "<soap/>"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("duplicate submit = %v, want already exists", err)
	}

	if len(calls) != 1 {
		t.Errorf("duplicate submit still reached RCC: %d requests", len(calls))
	}
}

// waitFor polls cond until it holds, failing after a few seconds
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(3 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for %s", what)
}

func TestRenewLoopRenewsUntilStopped(t *testing.T) {
	var (
		renewals atomic.Int32
		mu sync.Mutex
		lastBody string
	)

	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if call.action == "http://roblox.com/RenewLease" {
			renewals.Add(1)
			mu.Lock()

			lastBody = call.body

			mu.Unlock()
		}

		w.Write([]byte("ok"))
	})
	inst.kind = "host"
	p.renewSeconds = 1
	j := &job{
		id: "h1",
		kind: "host",
		instance: inst,
		stopRenew: make(chan struct{}),
	}
	inst.jobs[j.id] = j

	go p.renewLoop(j)

	waitFor(t, "a lease renewal", func() bool {
		return renewals.Load() >= 1
	})
	j.stopRenewing()
	mu.Lock()

	defer mu.Unlock()

	if !strings.Contains(lastBody, "<ns1:jobID>h1</ns1:jobID>") || !strings.Contains(lastBody, "<ns1:expirationInSeconds>1</ns1:expirationInSeconds>") {
		t.Errorf("renewal body = %q, want the job id and renewal seconds filled in", lastBody)
	}
}

func TestRenewLoopStopsOnFault(t *testing.T) {
	var renewals atomic.Int32

	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		renewals.Add(1)
		w.Write([]byte("<SOAP-ENV:Fault/>"))
	})
	inst.kind = "host"
	p.renewSeconds = 1
	j := &job{
		id: "h1",
		kind: "host",
		instance: inst,
		stopRenew: make(chan struct{}),
	}
	inst.jobs[j.id] = j

	defer j.stopRenewing()
	go p.renewLoop(j)

	waitFor(t, "the first renewal", func() bool {
		return renewals.Load() == 1
	})

	// the loop returned on the fault, so the next tick sends nothing more
	time.Sleep(650 * time.Millisecond)

	if n := renewals.Load(); n != 1 {
		t.Errorf("renewals after a fault = %d, want 1", n)
	}
}

func TestSubmitClosedWhileStartingClosesStartedJob(t *testing.T) {
	for _, kind := range []string{"host", "render"} {
		t.Run(kind, func(t *testing.T) {
			var (
				mu sync.Mutex
				events []string
				closeCalls int
			)

			openStarted := make(chan struct{})
			releaseOpen := make(chan struct{})

			var openOnce sync.Once

			p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
				switch call.action {
				case "http://roblox.com/OpenJobEx":
					mu.Lock()

					events = append(events, "open")

					mu.Unlock()
					openOnce.Do(func() {
						close(openStarted)
					})
					<-releaseOpen
					mu.Lock()

					events = append(events, "open-reply")

					mu.Unlock()
				case "http://roblox.com/CloseJob":
					mu.Lock()

					closeCalls++

					events = append(events, "close")

					mu.Unlock()
				}

				w.Write([]byte("ok"))
			})
			inst.kind = kind
			submitErr := make(chan error, 1)

			go func() {
				submitErr <- p.Submit("job1", kind, "<soap/>")
			}()

			<-openStarted
			p.CloseJob(kind, "job1")
			close(releaseOpen)

			if err := <-submitErr; err == nil || !strings.Contains(err.Error(), "closed before it started") {
				t.Errorf("submit error = %v, want a closed-before-start error", err)
			}

			waitFor(t, "the orphan close after OpenJobEx replies", func() bool {
				mu.Lock()

				defer mu.Unlock()

				return closeCalls >= 2 && events[len(events)-2] == "open-reply" && events[len(events)-1] == "close"
			})

			if p.getJob(kind, "job1") != nil {
				t.Errorf("a job closed during submit was left in the pool")
			}

			if len(inst.jobs) != 0 {
				t.Errorf("a job closed during submit left %d slots on its instance", len(inst.jobs))
			}
		})
	}
}

func TestSubmitHostJobRenewsLease(t *testing.T) {
	var renewals atomic.Int32

	p, _ := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if call.action == "http://roblox.com/RenewLease" {
			renewals.Add(1)
		}

		w.Write([]byte("ok"))
	})
	p.instances[0].kind = "host"
	p.renew = true
	p.renewSeconds = 1

	if err := p.Submit("h1", "host", "<soap/>"); err != nil {
		t.Fatal(err)
	}

	defer p.CloseJob("host", "h1")

	waitFor(t, "a lease renewal for the submitted job", func() bool {
		return renewals.Load() >= 1
	})
}

func TestSubmitRenderFinishedBeforeSOAPReply(t *testing.T) {
	started := make(chan struct{})
	reply := make(chan struct{})
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if call.action == "http://roblox.com/OpenJobEx" {
			close(started)
			<-reply
		} else {
			t.Errorf("unexpected SOAP action after render finished: %s", call.action)
		}
		w.Write([]byte("ok"))
	})

	result := make(chan error, 1)
	go func() {
		result <- p.Submit("job1", "render", "<soap/>")
	}()
	<-started
	p.freeRenderSlot("job1")
	close(reply)

	if err := <-result; err != nil {
		t.Errorf("finished render returned a startup error: %v", err)
	}
	if p.getJob("render", "job1") != nil || len(inst.jobs) != 0 {
		t.Error("finished render still holds a slot")
	}
}

func TestSubmitFailureClosesAnEmptyHostInstance(t *testing.T) {
	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		time.Sleep(200 * time.Millisecond)
	})
	inst.kind = "host"
	p.client.Timeout = 50 * time.Millisecond

	if err := p.Submit("1", "host", "<soap/>"); err == nil {
		t.Fatal("submit to a hung instance succeeded")
	}

	if inst.isAlive() {
		t.Errorf("a hung host instance was kept for the next start")
	}
}

func TestSubmitTimeoutClosesTheJobOnASharedInstance(t *testing.T) {
	closed := make(chan string, 1)

	p, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if call.action == "http://roblox.com/CloseJob" {
			closed <- call.body
			return
		}

		time.Sleep(200 * time.Millisecond)
	})
	inst.kind = "host"
	inst.jobs["other"] = &job{
		id: "other",
		kind: "host",
	}
	p.client.Timeout = 50 * time.Millisecond

	if err := p.Submit("1", "host", "<soap/>"); err == nil {
		t.Fatal("a timed out submit succeeded")
	}

	if !inst.isAlive() {
		t.Errorf("an instance with another job was closed")
	}

	select {
	case body := <-closed:
		if !strings.Contains(body, "<ns1:jobID>1</ns1:jobID>") {
			t.Errorf("close body = %q, want job 1", body)
		}
	default:
		t.Errorf("a job which may have started was left running on RCC")
	}
}

func TestIdleShutdownNeverKillsAnInstanceWithAJob(t *testing.T) {
	for range 500 {
		inst := testInstance(64989, "host", true, 0)
		p := &pool{
			maxJobs: 3,
			jobs: map[string]*job{},
			instances: []*rccInstance{inst},
		}
		picked := make(chan bool, 1)

		go func() {
			_, ok := p.pickInstance(&job{
				id: "1",
				kind: "host",
			})
			picked <- ok
		}()

		p.idleShutdown(inst)

		if ok := <-picked; ok && !inst.isAlive() {
			t.Fatal("an instance was given a job and then shut down as empty")
		}
	}
}

func TestSubmitStopsWaitingForADeadInstance(t *testing.T) {
	inst := testInstance(1, "host", true, 0)
	p := &pool{
		maxJobs: 3,
		client: &http.Client{},
		jobs: map[string]*job{},
		instances: []*rccInstance{inst},
	}
	result := make(chan error, 1)

	go func() {
		result <- p.Submit("1", "host", "<soap/>")
	}()

	time.Sleep(200 * time.Millisecond)
	inst.kill()

	select {
	case err := <-result:
		if err == nil {
			t.Error("a submit to a dead instance succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Error("the submit still waits for an instance which has died")
	}
}

func TestSubmitFinishedRenderSurvivesALostReply(t *testing.T) {
	var p *pool
	p, _ = testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		p.freeRenderSlot("job1")
		w.Write([]byte("<SOAP-ENV:Fault/>"))
	})

	if err := p.Submit("job1", "render", "<soap/>"); err != nil {
		t.Errorf("a finished render was reported as failed: %v", err)
	}
}
