package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
)

type (
	// a single RCCService process, tied to a dedicated port with `-Console <port>`
	rccInstance struct {
		port int
		exe string // resolved RCCService executable path, from findRCCExe

		// dedicated workload: "render" or "host"; instances never change kind
		kind string
		mu sync.Mutex
		jobs map[string]*job
		alive, started bool

		// process tracking for the detached spawn mode (used by idle shutdown)
		pid int
		child *exec.Cmd
		restarts int
	}

	// pool owns the RCC instances and the jobs running on them
	pool struct {
		maxJobs, basePort int
		expiration string // the template value; "9999999999" for jobs that are closed explicitly
		renewSeconds int
		renew bool
		spawnMode string
		client *http.Client
		mu sync.Mutex
		jobs map[string]*job
		instances []*rccInstance
		reserved map[int]struct{}
		stop chan struct{}
		shutdownOnce sync.Once
	}

	job struct {
		id, kind string // "render" or "host"
		instance *rccInstance // guarded by pool.mu
		renderFinished bool // terminal callback received, guarded by pool.mu
		stopRenew chan struct{}
		stopOnce, closeOnce sync.Once
	}
)

const (
	// RCCService.exe sits in the RCCService directory. It is looked for in the working directory first, then in its parent, since the Orbiter is usually run from the Orbiter directory of a checkout, with RCCService beside it
	exePathHere = "./RCCService/RCCService.exe"
	exePathParent = "../RCCService/RCCService.exe"

	// how many ports above the base a pool may use for RCC instances
	portWindow = 10000

	// RCC instances need a while to start listening on their SOAP port
	rccStartTimeout = 60 * time.Second

	// render jobs expire after 30 seconds in RCC, so a slot whose render never called back is freed a while after that
	renderSlotTimeout = 60 * time.Second

	// lease renewal is sent with this much time left before a job expires
	renewAt = 2

	// RCC's SOAP replies are short envelopes, so anything near this is broken
	maxSOAPResponseBytes = 1 << 20

	// rccProbeTimeout bounds each startup probe of an RCC instance's SOAP port
	rccProbeTimeout = 5 * time.Second
)

var (
	// errSOAPFault marks an RCC response carrying a SOAP fault, which this RCC build returns for malformed requests instead of proper HTTP errors
	errSOAPFault = errors.New("RCCService returned a SOAP fault")

	// rccDLLs are the non-system DLLs RCCService.exe imports from its own folder. A missing or invalid one kills the process at load time, behind a dialog nobody at the machine may see, so spawn checks for them up front
	rccDLLs = []string{"fmod.dll", "VMProtectSDK32.dll", "msvcp110.dll", "msvcr110.dll", "OPENGL32.dll"}

	// rccSystemDLLs are likewise imported by RCCService.exe, but shipped only with the legacy DirectX runtime rather than in the RCCService folder, and often absent on a modern Windows install. They are checked in the system directories instead.
	rccSystemDLLs = []string{"d3dx9_43.dll"}

	// rccProbeClient is the client waitForRCC uses, with a timeout so a half-open SOAP port can't block the startup wait forever
	rccProbeClient = &http.Client{
		Timeout: rccProbeTimeout,
	}
)

// checkDLL reports whether path is a DLL at all: present, and carrying the MZ header every Windows DLL starts with. A placeholder or truncated restore fails the header check instead of killing RCC at load time.
func checkDLL(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}

	defer f.Close()

	var magic [2]byte

	if _, err := io.ReadFull(f, magic[:]); err != nil {
		return fmt.Errorf("%s is too short to be a DLL: %w", path, err)
	}

	if magic != [2]byte{'M', 'Z'} {
		return fmt.Errorf("%s is not a valid DLL (no MZ header), restore it from git", path)
	}

	return nil
}

// checkSystemDLLs reports whether every dll is installed under root's system directories. A 32-bit process finds a DLL in either System32 (through WOW64 redirection) or SysWOW64, so either location counts.
func checkSystemDLLs(dlls []string, root string) error {
	if root == "" {
		root = `C:\Windows`
	}

	for _, dll := range dlls {
		var found bool

		for _, dir := range []string{"System32", "SysWOW64"} {
			if err := checkDLL(filepath.Join(root, dir, dll)); err == nil {
				found = true
				break
			}
		}

		if !found {
			return fmt.Errorf("RCCService needs the system DLL %s, which is not installed: install the DirectX End-User Runtime (June 2010)", dll)
		}
	}

	return nil
}

// findRCCExe resolves where RCCService.exe actually is, preferring the working directory and falling back to its parent. A missing executable would otherwise surface as spawn loops and a bare exit status, so findRCCExe refuses it up front.
func findRCCExe() (string, error) {
	var err error

	for _, path := range []string{exePathHere, exePathParent} {
		if _, err = os.Stat(path); err != nil {
			continue
		}

		// name every missing or invalid DLL at once, so a folder stripped of several files is restored in one pass rather than one refusal per file
		var problems []string

		for _, dll := range rccDLLs {
			if err := checkDLL(filepath.Join(filepath.Dir(path), dll)); err != nil {
				problems = append(problems, fmt.Sprintf("%s (%v)", dll, err))
			}
		}

		if len(problems) > 0 {
			return "", fmt.Errorf("RCCService at %s needs these DLLs beside it: %s", path, strings.Join(problems, ", "))
		}

		if runtime.GOOS == "windows" {
			if err := checkSystemDLLs(rccSystemDLLs, os.Getenv("SystemRoot")); err != nil {
				return "", err
			}
		}

		return path, nil
	}

	return "", fmt.Errorf("RCCService executable not found at %s or %s: %w", exePathHere, exePathParent, err)
}

// stopRenewing ends a job's lease renewal. Crash cleanup, closing and failed submits can race to do this, and closing the channel twice would panic
func (j *job) stopRenewing() {
	j.stopOnce.Do(func() {
		close(j.stopRenew)
	})
}

// jobKey keys jobs by kind and id, so a numeric render id can't collide with a host place id
func jobKey(kind, id string) string {
	return kind + "/" + id
}

// newPool builds the job pool. reserved are ports the Orbiter itself listens on
func newPool(cfg config, reserved ...int) *pool {
	expiration := strconv.Itoa(cfg.HostExpiration)

	if cfg.HostExpiration == 0 {
		expiration = "9999999999"
	}

	p := &pool{
		maxJobs: cfg.MaxJobsPerRCC,
		basePort: cfg.RCCBasePort,
		expiration: expiration,
		renewSeconds: cfg.HostExpiration,
		renew: cfg.HostExpiration > 0,
		spawnMode: cfg.RCCSpawn,
		client: &http.Client{
			Timeout: rccStartTimeout,
		},
		jobs: make(map[string]*job),
		reserved: make(map[int]struct{}),
		stop: make(chan struct{}),
	}

	for _, port := range reserved {
		p.reserved[port] = struct{}{}
	}

	return p
}

// newSOAPRequest builds a SOAP POST with the headers RCCService expects
func newSOAPRequest(port int, action, body string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://localhost:%d", port), strings.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", action)

	return req, nil
}

// parsePidOutput reads a pid from the lookup's output. No output means no such process has appeared yet, which callers polling for it should treat as (0, nil), not a failure. When several processes match, the first pid wins.
func parsePidOutput(out []byte) (int, error) {
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, nil
	}

	return strconv.Atoi(fields[0])
}

// findPid looks up the pid of the RCCService process running a -Console <port>
func findPid(port int) (int, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", `(Get-CimInstance Win32_Process -Filter "Name='RCCService.exe'" -ErrorAction Stop | Where-Object { $_.CommandLine -match [regex]::Escape('-Console `+strconv.Itoa(port)+`') }).ProcessId`).Output()
	if err != nil {
		return 0, err
	}

	return parsePidOutput(out)
}

func (p *pool) allocPort() (int, error) {
	p.mu.Lock()

	defer p.mu.Unlock()

	for port := p.basePort; port < p.basePort+portWindow; port++ {
		if _, isReserved := p.reserved[port]; isReserved {
			continue
		}

		// if we're able to bind the port, it's free - RCC should be able to grab it
		conn, err := portProbe.Listen(context.Background(), "tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue
		}

		conn.Close()

		p.reserved[port] = struct{}{}

		return port, nil
	}

	return 0, errors.New("no available ports")
}

// getJob returns the job of a kind with an id, or nil
func (p *pool) getJob(kind, id string) *job {
	p.mu.Lock()

	defer p.mu.Unlock()

	return p.jobs[jobKey(kind, id)]
}

// instanceOf reads a job's instance under the pool lock
func (p *pool) instanceOf(j *job) *rccInstance {
	p.mu.Lock()

	defer p.mu.Unlock()

	return j.instance
}

// pickInstance places a job on the same-kind instance with the fewest active jobs; ok = one had room. The slot is taken under the pool lock, so concurrent submits can't both see the same free slot and push an instance past maxJobs. Render and host instances never share jobs
func (p *pool) pickInstance(j *job) (instance *rccInstance, ok bool) {
	p.mu.Lock()

	defer p.mu.Unlock()

	fewest := p.maxJobs

	for _, ins := range p.instances {
		if ins.kind != j.kind {
			continue
		}

		ins.mu.Lock()

		alive := ins.alive
		n := len(ins.jobs)

		ins.mu.Unlock()

		if alive && n < fewest {
			instance, fewest = ins, n
		}
	}

	if instance == nil {
		return nil, false
	}

	instance.mu.Lock()

	defer instance.mu.Unlock()

	// the instance may have died since it was counted
	if !instance.alive {
		return nil, false
	}

	instance.jobs[j.id] = j
	j.instance = instance

	return instance, true
}

// release forgets an instance that has stopped for good, so its port can be used again
func (p *pool) release(i *rccInstance) {
	p.mu.Lock()

	defer p.mu.Unlock()

	delete(p.reserved, i.port)

	p.instances = slices.DeleteFunc(p.instances, func(x *rccInstance) bool {
		return x == i
	})
}

// removeJob forgets a job, unless its id has since been taken by another one
func (p *pool) removeJob(j *job) {
	p.mu.Lock()

	defer p.mu.Unlock()

	if key := jobKey(j.kind, j.id); p.jobs[key] == j {
		delete(p.jobs, key)
	}
}

// freeRenderJob frees a render job's slot. Host jobs are closed with CloseJob
func (p *pool) freeRenderJob(j *job) {
	if j == nil || j.kind != "render" {
		return
	}

	if instance := p.instanceOf(j); instance != nil {
		instance.mu.Lock()

		// only this job's own slot, as a newer job may have taken its id
		if instance.jobs[j.id] == j {
			delete(instance.jobs, j.id)
		}
		instance.mu.Unlock()
	}

	p.removeJob(j)
}

// freeRenderSlot frees a render job's slot once its render has finished
func (p *pool) freeRenderSlot(id string) {
	p.mu.Lock()
	j := p.jobs[jobKey("render", id)]
	if j != nil {
		j.renderFinished = true
	}
	p.mu.Unlock()

	p.freeRenderJob(j)
}

// sleep waits for d unless the pool starts shutting down first; it reports false when interrupted
func (p *pool) sleep(d time.Duration) bool {
	if p.stop == nil {
		time.Sleep(d)
		return true
	}

	timer := time.NewTimer(d)

	defer timer.Stop()

	select {
	case <-p.stop:
		return false
	case <-timer.C:
		return true
	}
}

// stopped reports whether the pool has begun shutting down
func (p *pool) stopped() bool {
	if p.stop == nil {
		return false
	}

	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// rccArgv is the command line that starts an RCC instance on a port
func rccArgv(exe string, port int) []string {
	argv := []string{exe, "-Console", strconv.Itoa(port)}

	if runtime.GOOS != "windows" {
		argv = append([]string{"wine"}, argv...)
	}

	return argv
}

// isAlive reports whether an instance may still be given jobs
func (i *rccInstance) isAlive() bool {
	i.mu.Lock()

	defer i.mu.Unlock()

	return i.alive
}

// retire marks an instance dead if it holds no jobs, and reports whether it did. Both happen under the lock pickInstance places jobs with, so an instance can't be given a job and then killed for being empty
func (i *rccInstance) retire() bool {
	i.mu.Lock()

	defer i.mu.Unlock()

	if !i.alive || len(i.jobs) > 0 {
		return false
	}

	i.alive = false

	return true
}

// kill stops an instance: alive=false, then removes the process itself
func (i *rccInstance) kill() {
	i.mu.Lock()

	i.alive = false
	child := i.child
	pid := i.pid

	i.mu.Unlock()

	switch {
	case child != nil && child.Process != nil:
		child.Process.Kill()
	case pid > 0:
		if err := exec.Command("taskkill", "/F", "/PID", strconv.Itoa(pid), "/T").Run(); err != nil {
			Log(c.InRed(fmt.Sprintf("Failed to kill RCCService instance %d (pid %d): %v", i.port, pid, err)))
		}
	}

	Log(c.InYellow(fmt.Sprintf("RCCService instance on port %d shut down", i.port)))
}

// idleShutdown closes an instance if it's a host instance with no active jobs left; the always-on render instance is never shut down this way
func (p *pool) idleShutdown(instance *rccInstance) {
	if instance == nil || instance.kind != "host" {
		return
	}

	if !instance.retire() {
		return
	}

	Log(c.InYellow(fmt.Sprintf("Host instance on port %d has no active jobs, closing it...", instance.port)))
	instance.kill()
}

// shutdown stops every RCC instance in the pool and prevents new ones from spawning
func (p *pool) shutdown() {
	p.shutdownOnce.Do(func() {
		p.mu.Lock()
		if p.stop != nil {
			close(p.stop)
		}

		instances := slices.Clone(p.instances)

		p.mu.Unlock()

		for _, instance := range instances {
			instance.kill()
		}
	})
}

// trackPid finds the pid of a detached instance, so it can be killed later. It reports whether the process appeared at all within the polling window.
func (i *rccInstance) trackPid() bool {
	for range 15 {
		time.Sleep(1 * time.Second)

		if pid, err := findPid(i.port); err != nil {
			Log(c.InYellow(fmt.Sprintf("Pid lookup failed for instance %d: %v", i.port, err)))
		} else if pid > 0 {
			i.mu.Lock()

			i.pid = pid

			i.mu.Unlock()

			return true
		}
	}

	return false
}

// readAndCloseBody reads an HTTP response body, refusing one over limit bytes, and closes it
func readAndCloseBody(body io.ReadCloser, limit int64) ([]byte, error) {
	defer body.Close()

	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response is over %d bytes", limit)
	}

	return b, nil
}

// postSOAP sends a SOAP body to an instance and returns its response. On a fault the response is still returned, alongside an error wrapping errSOAPFault.
func (p *pool) postSOAP(port int, action, body string) ([]byte, error) {
	req, err := newSOAPRequest(port, action, body)
	if err != nil {
		return nil, err
	}

	res, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request to RCCService: %w", err)
	}

	response, err := readAndCloseBody(res.Body, maxSOAPResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("read RCCService response: %w", err)
	}

	if strings.Contains(string(response), "SOAP-ENV:Fault") {
		return response, fmt.Errorf("%w: %s", errSOAPFault, response)
	}

	return response, nil
}

// closeJobOn sends a CloseJob request to an instance, logging a refusal or failure. This RCC build only implements CloseJob (CloseJobEx doesn't exist on it)
func (p *pool) closeJobOn(instance *rccInstance, id string) {
	const method = "CloseJob"

	body := strings.ReplaceAll(closeTemplate, "_TASK_ID", xmlText.Replace(id))

	if response, err := p.postSOAP(instance.port, "http://roblox.com/"+method, body); errors.Is(err, errSOAPFault) {
		Log(c.InRed(fmt.Sprintf("RCCService rejected close of job %s: %s", id, string(response))))
	} else if err != nil {
		Log(c.InRed(fmt.Sprintf("Failed to close job %s: %s", id, err.Error())))
	}
}

// CloseJob sends a CloseJob request to the job's instance and frees its slot. Closing an unknown job does nothing
func (p *pool) CloseJob(kind, id string) {
	j := p.getJob(kind, id)
	if j == nil {
		return
	}

	j.closeOnce.Do(func() {
		j.stopRenewing()

		instance := p.instanceOf(j)
		if instance != nil {
			// the job's slot is freed below whether the close lands or not
			p.closeJobOn(instance, id)
			instance.mu.Lock()
			delete(instance.jobs, id)
			instance.mu.Unlock()
		}

		p.removeJob(j)
		p.idleShutdown(instance)
	})
}

// renewLoop keeps a hosting job's lease renewed while the pool holds it
func (p *pool) renewLoop(j *job) {
	interval := time.Duration(p.renewSeconds) * time.Second / renewAt
	ticker := time.NewTicker(interval)

	defer ticker.Stop()

	for {
		select {
		case <-j.stopRenew:
			return
		case <-ticker.C:
			instance := p.instanceOf(j)
			if instance == nil {
				return
			}

			instance.mu.Lock()

			alive := instance.alive
			_, stillOnInstance := instance.jobs[j.id]

			instance.mu.Unlock()

			if !alive || !stillOnInstance {
				return
			}

			body := strings.NewReplacer("_TASK_ID", xmlText.Replace(j.id), "_RENEW_SECONDS", strconv.Itoa(p.renewSeconds)).Replace(renewTemplate)

			// a fault here likely means the renew template doesn't fit this RCC build; log it instead of sending more renewals for nothing
			if response, err := p.postSOAP(instance.port, "http://roblox.com/RenewLease", body); errors.Is(err, errSOAPFault) {
				Log(c.InRed(fmt.Sprintf("RCCService rejected lease renewal of job %s: %s; stopping renewals", j.id, string(response))))
				return
			} else if err != nil {
				Log(c.InYellow(fmt.Sprintf("Failed to renew lease of job %s: %s", j.id, err.Error())))
				continue
			}
		}
	}
}

// spawnAlive checks whether an instance's process still exists, going by the tracked pid when available, or by its `-Console <port>` command line otherwise
func spawnAlive(i *rccInstance) bool {
	i.mu.Lock()

	pid := i.pid

	i.mu.Unlock()

	if pid > 0 {
		out, err := exec.Command("tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/NH").Output()
		if err != nil {
			Log(c.InYellow(fmt.Sprintf("Liveness check failed for instance %d: %v", i.port, err)))
			return true // unknown: don't kill a possibly-alive instance on a fluke
		}

		return strings.Contains(string(out), "RCCService.exe")
	}

	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command", `if (Get-CimInstance Win32_Process -Filter "Name='RCCService.exe'" -ErrorAction Stop | Where-Object { $_.CommandLine -match [regex]::Escape('-Console `+strconv.Itoa(i.port)+`') }) { Write-Output alive }`).Output()
	if err != nil {
		// if the check can't run, be conservative and let the instance live
		Log(c.InYellow(fmt.Sprintf("Liveness check failed for instance %d: %v", i.port, err)))
		return true
	}

	return strings.TrimSpace(string(out)) == "alive"
}

// spawnDetached launches an RCCService instance exactly like a manual start: a fully detached, separate console process. Liveness is polled instead of waiting on process handles
func spawnDetached(i *rccInstance) error {
	absExe, err := filepath.Abs(i.exe)
	if err != nil {
		return err
	}

	cmd := childExec("cmd", "/C", "start", "RCCService "+strconv.Itoa(i.port), absExe, "-Console", strconv.Itoa(i.port))
	cmd.Dir = filepath.Dir(absExe)

	// returns once cmd.exe has launched RCC; RCC keeps running on its own
	return cmd.Run()
}

// run keeps an instance's process alive until the instance is told to die
func (p *pool) run(i *rccInstance) {
	for {
		if p.stopped() {
			return
		}

		Log(c.InYellow(fmt.Sprintf("Starting RCCService instance on port %d from %s", i.port, i.exe)))

		switch p.spawnMode {
		case modeDetached:
			if err := spawnDetached(i); err != nil {
				Log(c.InRed(fmt.Sprintf("Failed to spawn RCCService on port %d: %s", i.port, err.Error())))

				if !p.sleep(10 * time.Second) {
					return
				}

				continue
			}

			// a detached RCC that never appears never opened its port either, and its own console output is gone with it, so say so plainly instead of only reporting a later stop
			if !i.trackPid() {
				Log(c.InRed(fmt.Sprintf("RCCService did not start on port %d: no process running %s -Console %d appeared", i.port, i.exe, i.port)))
			}

			// a kill while the pid was still unknown had no process to stop
			if p.stopped() || !i.isAlive() {
				i.kill()
				return
			}

			for spawnAlive(i) {
				if !p.sleep(3 * time.Second) {
					return
				}
			}
		default:
			argv := rccArgv(i.exe, i.port)
			cmd := childExec(argv[0], argv[1:]...)
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr

			// RCC loads its content and settings by relative path, so run it from its own folder like the detached mode does
			if absExe, err := filepath.Abs(i.exe); err == nil {
				cmd.Dir = filepath.Dir(absExe)
			}

			i.mu.Lock()
			if !i.alive || p.stopped() {
				i.mu.Unlock()
				return
			}

			// Start under the instance lock, so a concurrent shutdown can never miss the process between setting child and it starting
			if err := cmd.Start(); err != nil {
				i.mu.Unlock()
				Log(err.Error())
			} else {
				i.child = cmd

				i.mu.Unlock()

				if err := cmd.Wait(); err != nil {
					Log(err.Error())
				}
			}
		}

		i.mu.Lock()

		// only render instances restart themselves; a host instance that stopped is finished. It's marked dead along with losing its jobs, so it can't be given another one in between
		if i.kind != "render" {
			i.alive = false
		}

		alive := i.alive

		// a restarted process has to open its SOAP port again before submits can reach it
		i.started = false

		// Windows may give the old pid to an unrelated process, which a later kill must not stop
		i.pid = 0

		// if the process stopped, all of its jobs died with it: free them up (renders can be re-requested by the Site, and hosts are culled by the gameserver trackers)
		lost := make([]*job, 0, len(i.jobs))

		for id := range i.jobs {
			lost = append(lost, i.jobs[id])

			delete(i.jobs, id)
		}
		i.mu.Unlock()

		for _, j := range lost {
			p.removeJob(j)
			j.stopRenewing()
		}

		if !alive {
			return
		}

		i.restarts++

		Log(c.InRed(fmt.Sprintf("RCCService instance on port %d has stopped. Restarting... (#%d)", i.port, i.restarts)))

		// back off on fast failures (a spawn error would otherwise flood restarts)
		if i.restarts > 3 {
			if !p.sleep(time.Duration(min(30, i.restarts)) * time.Second) {
				return
			}
		}
	}
}

// spawn adds an instance to the pool and starts its process on a newly allocated port. A non-nil j is placed on it before any other submit can see it
func (p *pool) spawn(kind string, j *job) (*rccInstance, error) {
	exe, err := findRCCExe()
	if err != nil {
		return nil, err
	}

	port, err := p.allocPort()
	if err != nil {
		return nil, err
	}

	instance := &rccInstance{
		port: port,
		exe: exe,
		kind: kind,
		jobs: make(map[string]*job),
		alive: true,
	}

	p.mu.Lock()
	if p.stopped() {
		p.mu.Unlock()
		return nil, errors.New("pool is shutting down")
	}

	if j != nil {
		instance.jobs[j.id] = j
		j.instance = instance
	}

	p.instances = append(p.instances, instance)

	p.mu.Unlock()

	go func() {
		p.run(instance)
		p.release(instance)
	}()

	return instance, nil
}

// waitForRCC polls an instance's SOAP port until it responds. It gives up early once the instance is dead, or has lost the job j (if there is one) in a crash
func (p *pool) waitForRCC(i *rccInstance, j *job) error {
	for start := time.Now(); time.Since(start) < rccStartTimeout; time.Sleep(100 * time.Millisecond) {
		if !i.isAlive() || j != nil && p.getJob(j.kind, j.id) != j {
			return fmt.Errorf("RCC instance on port %d stopped before it responded", i.port)
		}

		if res, err := rccProbeClient.Get(fmt.Sprintf("http://localhost:%d", i.port)); err == nil {
			res.Body.Close()
			return nil
		}
	}

	return fmt.Errorf("RCC instance on port %d did not respond within %s", i.port, rccStartTimeout)
}

// Submit adds a job to the pool, sends the SOAP request to an instance (spawning a new instance if they're all full), and starts lease renewal for host jobs
func (p *pool) Submit(id, kind, soap string) error {
	p.mu.Lock()
	key := jobKey(kind, id)
	if _, exists := p.jobs[key]; exists {
		p.mu.Unlock()
		return errors.New("job " + id + " already exists")
	}

	j := &job{
		id: id,
		kind: kind,
		stopRenew: make(chan struct{}),
	}
	p.jobs[key] = j

	p.mu.Unlock()

	var instance *rccInstance

	// fail undoes everything this submit has taken so far
	fail := func(err error) error {
		if instance != nil {
			instance.mu.Lock()

			// only this job's own slot, as a newer job may have taken its id
			if instance.jobs[id] == j {
				delete(instance.jobs, id)
			}
			instance.mu.Unlock()
		}

		j.stopRenewing()
		p.removeJob(j)

		// an empty host instance is closed rather than reused, so one which has hung can't fail every later start too
		p.idleShutdown(instance)

		return err
	}

	instance, ok := p.pickInstance(j)
	if !ok {
		Log(c.InBlue(fmt.Sprintf("All %s RCCService instances are full, spawning a new one...", kind)))

		var err error

		instance, err = p.spawn(kind, j)
		if err != nil {
			return fail(fmt.Errorf("spawn new RCCService instance: %w", err))
		}
	}

	instance.mu.Lock()

	started := instance.started

	instance.mu.Unlock()

	if !started {
		if err := p.waitForRCC(instance, j); err != nil {
			return fail(err)
		}

		instance.mu.Lock()

		instance.started = true

		instance.mu.Unlock()
	}

	// a close request for the same id, or a crash, may have removed the job while its instance was found and started
	if p.getJob(kind, id) != j {
		return fail(errors.New("job " + id + " was closed before it started"))
	}

	response, err := p.postSOAP(instance.port, "http://roblox.com/OpenJobEx", soap)

	// BatchJobEx delivers the terminal callback before the SOAP reply, so a finished render has succeeded even if RCC then faults or its reply is lost
	p.mu.Lock()

	finished := j.renderFinished
	active := p.jobs[key] == j

	p.mu.Unlock()

	if finished {
		if err != nil {
			Log(c.InYellow(fmt.Sprintf("Render %s finished, but its RCCService request failed: %s", id, err.Error())))
		}

		return nil
	}

	// on a fault the job doesn't count as active, so fail undoes the submit
	if err != nil {
		err = fail(err)

		// without a fault RCC may still have started the job, or be about to. Render jobs expire by themselves
		if kind == "host" && !errors.Is(err, errSOAPFault) && instance.isAlive() {
			p.closeJobOn(instance, id)
		}

		return err
	}

	// an explicit close or a lost job leaves an orphan to clean up
	if !active {
		p.closeJobOn(instance, id)
		return fail(errors.New("job " + id + " was closed before it started"))
	}

	Log(c.InBlue(fmt.Sprintf("[submit] %s (%s) on instance port %d - RCC replied: %s", id, kind, instance.port, strings.TrimSpace(string(response)))))
	Log(c.InGreen(fmt.Sprintf("Job %s (%s) started on instance port %d", id, kind, instance.port)))

	// hosting jobs get their leases renewed, render jobs expire by themselves, and a render that never calls back must not hold its slot forever
	switch {
	case kind == "host" && p.renew:
		go p.renewLoop(j)
	case kind == "render":
		time.AfterFunc(renderSlotTimeout, func() {
			p.freeRenderJob(j)
		})
	}

	return nil
}

// start spawns the always-on render instance and waits until it answers
func (p *pool) start() error {
	instance, err := p.spawn("render", nil)
	if err != nil {
		return fmt.Errorf("spawn initial RCCService instance: %w", err)
	}

	Log(c.InPurple("Waiting for RCCService to start..."))

	if err := p.waitForRCC(instance, nil); err != nil {
		return err
	}

	instance.mu.Lock()

	instance.started = true

	instance.mu.Unlock()

	return nil
}
