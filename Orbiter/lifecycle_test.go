package main

import (
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeEngineEnv makes the test binary act as an RCCService or Studio process
const fakeEngineEnv = "ORBITER_TEST_FAKE_ENGINE"

// installFakeEngines sets up a working directory where RCC instances and Studio run this test binary, through a stand-in for wine
func installFakeEngines(t *testing.T) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script in place of wine")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Chdir(t.TempDir())

	files := map[string]string{
		"bin/wine": "#!/bin/sh\nexec '" + self + "' \"$@\"\n",
		exePathHere: "",
		"Versions/version-version/" + exeName: "",
		"Versions/version-version/content/fonts.txt": "",
	}

	for _, dll := range rccDLLs {
		files[filepath.Join("RCCService", dll)] = "MZ"
	}

	for path, content := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	bin, err := filepath.Abs("bin")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(fakeEngineEnv, "1")
}

// however starts, closes, statuses, and crashes interleave, nothing may be left holding a port, a slot, a token, or a goroutine
func TestGameserverLifecycleLeavesNothingBehind(t *testing.T) {
	const (
		firstID = 24_100
		places = 6
		rounds = 25
	)

	installFakeEngines(t)

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch studioMap := r.Header.Get("X-Mercury-Studio-Map"); {
		case !strings.HasSuffix(r.URL.Path, "/serve"):
			w.Write([]byte("<roblox></roblox>"))
		case studioMap != "":
			w.Write([]byte(testStudioBody + "game:Load('rbxasset://" + studioMap + "')"))
		default:
			w.Write([]byte(serveLoadscript))
		}
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL
	o.pool.basePort = 45_000
	before := runtime.NumGoroutine()
	private, loopback := o.privateMux(), o.loopbackMux()

	var (
		wg sync.WaitGroup
		started atomic.Int32
	)

	for id := firstID; id < firstID+places; id++ {
		path := fmt.Sprintf("/gameserver/%d", id)

		// two callers per place, so that starts and closes of the same one overlap
		for range 2 {
			wg.Go(func() {
				for range rounds {
					switch rand.IntN(5) {
					case 0, 1:
						engine := []string{engineRCC, engineStudio}[rand.IntN(2)]
						begun := time.Now()
						rec := serve(private, "PUT", path+"?engine="+engine, testKey)

						if elapsed := time.Since(begun); elapsed > 5*time.Second {
							t.Errorf("a start hung for %s: %s", elapsed, rec.Body)
						}

						if rec.Code == http.StatusAccepted {
							started.Add(1)
						}

						// a port still in use isn't checked for, as another child process may hold a copy of its socket for the moment between fork and exec
						if strings.Contains(rec.Body.String(), "already exists") {
							t.Errorf("a start collided with an earlier server: %s", rec.Body)
						}
					case 2, 3:
						serve(private, "DELETE", path, testKey)
					case 4:
						o.pingMu.Lock()

						token := o.pingTokens[hostPingKey(id)]

						o.pingMu.Unlock()

						if token != "" {
							serveBody(loopback, "POST", fmt.Sprintf("/hostping/%d/%s", id, token), "", []string{"Ready", "Heartbeat", "Unoccupied"}[rand.IntN(3)])
						}
					}
				}
			})
		}
	}

	wg.Wait()

	if started.Load() < rounds {
		t.Errorf("only %d starts succeeded, too few to test anything", started.Load())
	}

	for id := firstID; id < firstID+places; id++ {
		serve(private, "DELETE", fmt.Sprintf("/gameserver/%d", id), testKey)
	}

	waitFor(t, "the servers to be forgotten", func() bool {
		o.gsMu.Lock()

		defer o.gsMu.Unlock()

		return len(o.servers)+len(o.starting)+len(o.pending) == 0
	})
	waitFor(t, "the instances to be released", func() bool {
		o.pool.mu.Lock()

		defer o.pool.mu.Unlock()

		// the 3 ports of the Orbiter's own listeners stay reserved
		return len(o.pool.instances)+len(o.pool.jobs) == 0 && len(o.pool.reserved) == 3
	})

	if files, _ := filepath.Glob("Versions/version-version/content/studio-*"); len(files) != 0 {
		t.Errorf("Studio files were left behind: %v", files)
	}

	if n := len(o.pingTokens); n != 0 {
		t.Errorf("%d ping tokens were left behind", n)
	}

	for id := firstID; id < firstID+places; id++ {
		relay, err := startRelay(id)
		if err != nil {
			t.Errorf("the relay port of %d was left bound: %v", id, err)
			continue
		}

		relay.close()
	}

	http.DefaultClient.CloseIdleConnections()
	o.pool.client.CloseIdleConnections()
	o.site.CloseIdleConnections()
	// trackers of stopped servers notice within half a second
	waitFor(t, "goroutines to end", func() bool {
		return runtime.NumGoroutine() <= before+5
	})
}

// runFakeRCC answers SOAP requests on the port after -Console, and sometimes crashes instead
func runFakeRCC() {
	port := os.Args[len(os.Args)-1]

	if rand.IntN(6) == 0 {
		os.Exit(1)
	}

	time.Sleep(time.Duration(rand.IntN(50)) * time.Millisecond)
	http.ListenAndServe("127.0.0.1:"+port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)

		switch rand.IntN(20) {
		case 0:
			os.Exit(1)
		case 1:
			w.Write([]byte("<SOAP-ENV:Fault/>"))
		default:
			if r.Header.Get("SOAPAction") == "http://roblox.com/CloseJob" {
				w.Write([]byte(closeReply))
				return
			}
			w.Write([]byte("ok"))
		}
	}))
}

func TestMain(m *testing.M) {
	switch {
	case os.Getenv(fakeEngineEnv) == "":
		os.Exit(m.Run())
	case slices.Contains(os.Args, "-Console"):
		runFakeRCC()
	default:
		// a Studio which never listens, and closes by itself
		time.Sleep(time.Duration(rand.IntN(300)) * time.Millisecond)
	}
}
