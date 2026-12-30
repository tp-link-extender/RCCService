package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
		exited bool // host process exit observed, guarded by pool.mu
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
		unconfirmed map[string]*rccInstance // host jobs without a CloseJob acknowledgement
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
		closeErr error
	}
)

const (
	// RCCService.exe sits in the RCCService directory. It is looked for in the working directory first, then in its parent, since the Orbiter is usually run from the Orbiter directory of a checkout, with RCCService beside it
	exePathHere = "./RCCService/RCCService.exe"
	exePathParent = "../RCCService/RCCService.exe"
	// how many ports above the base a pool may use for RCC instances
	portWindow = 10_000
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
		client: {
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

		p.reserved[port] = {}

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

// idleShutdown closes an instance if it's a host instance with no active jobs left; the always-on render instance is never shut down this way
func (*pool) idleShutdown(instance *rccInstance) {
	if instance == nil || instance.kind != "host" {
		return
	}

	if !instance.retire() {
		return
	}

	Log(c.InYellow(fmt.Sprintf("Host instance on port %d has no active jobs, closing it...", instance.port)))
	instance.kill()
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

// CloseJob sends a CloseJob request to the job's instance and frees its slot. Closing an unknown job does nothing
func (p *pool) CloseJob(kind, id string) error {
	j := p.getJob(kind, id)
	if j == nil {
		return nil
	}

	j.closeOnce.Do(func() {
		j.stopRenewing()

		instance := p.instanceOf(j)
		if instance != nil {
			// the job's slot is freed below whether the close lands or not
			j.closeErr = p.closeJobOn(context.Background(), instance, id)
			instance.mu.Lock()
			delete(instance.jobs, id)
			instance.mu.Unlock()
		}

		p.removeJob(j)
		p.idleShutdown(instance)
	})

	return j.closeErr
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

// shutdown stops every RCC instance in the pool and prevents new ones from spawning
func (p *pool) shutdown() {
	p.shutdownOnce.Do(func() {
		p.mu.Lock()
		close(p.stop)

		instances := slices.Clone(p.instances)

		p.mu.Unlock()

		for _, instance := range instances {
			instance.kill()
		}
	})
}

// sleep waits for d unless the pool starts shutting down first; it reports false when interrupted
func (p *pool) sleep(d time.Duration) bool {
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
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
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

		if i.kind == "host" {
			p.mu.Lock()
			i.exited = true
			for id, instance := range p.unconfirmed {
				if instance == i {
					delete(p.unconfirmed, id)
				}
			}
			p.mu.Unlock()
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

	if kind == "host" && p.unconfirmed[id] != nil {
		p.mu.Unlock()
		return errors.New("previous RCC job shutdown is unconfirmed")
	}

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

	active := p.jobs[key] == j
	finished := j.renderFinished

	p.mu.Unlock()

	if finished {
		if err != nil {
			Log(c.InYellow(fmt.Sprintf("Render %s finished, but its RCCService request failed: %s", id, err.Error())))
		}

		return nil
	}

	// on a fault the job doesn't count as active, so fail undoes the submit
	if err != nil {
		// without a fault RCC may still have started the job, or be about to. Render jobs expire by themselves
		if kind == "host" && !errors.Is(err, errSOAPFault) && instance.isAlive() {
			p.closeJobOn(context.Background(), instance, id)
		}

		return fail(err)
	}

	// an explicit close or a lost job leaves an orphan to clean up
	if !active {
		p.closeJobOn(context.Background(), instance, id)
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
