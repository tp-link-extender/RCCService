package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	c "github.com/TwiN/go-color"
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
