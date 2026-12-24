package main

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

//go:embed testdata/mockengine.luau
var mockEngine string

// checkSite stands in for the Site's checkplayers route, answering through respond. Like SvelteKit in production, it refuses a POST which a form on another site could have sent
func checkSite(t *testing.T, respond http.HandlerFunc) (o *orbiter, check func(id, body string) *httptest.ResponseRecorder) {
	t.Helper()

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType := r.Header.Get("Content-Type"); contentType != "application/json" {
			t.Errorf("the Site was sent %q", contentType)
			http.Error(w, "Cross-site POST form submissions are forbidden", http.StatusForbidden)

			return
		}

		respond(w, r)
	}))

	t.Cleanup(site.Close)

	o = testOrbiter(t)
	o.cfg.SiteURL = site.URL

	token, err := o.issuePingToken(hostPingKey(7))
	if err != nil {
		t.Fatal(err)
	}

	o.registerServer(7, newGameserver(7, engineRCC, &udpRelay{}))

	return o, func(id, body string) *httptest.ResponseRecorder {
		return serveBody(o.loopbackMux(), http.MethodPost, "/checkplayers/"+id+"/"+token, "", body)
	}
}

// ticketArray is a player check's body
func ticketArray(tickets ...string) string {
	b, _ := json.Marshal(tickets)

	return string(b)
}

// waitForAnswer waits until no question to the Site is in flight
func waitForAnswer(t *testing.T, o *orbiter) {
	t.Helper()

	server, _ := o.gameserverByID(7)

	waitFor(t, "the Site's answer", func() bool {
		server.players.mu.Lock()

		defer server.players.mu.Unlock()

		return !server.players.asking
	})
}

func expectAnswer(t *testing.T, rec *httptest.ResponseRecorder, code int, body string) {
	t.Helper()

	if rec.Code != code || rec.Body.String() != body {
		t.Errorf("answer = %d %q, want %d %q", rec.Code, rec.Body, code, body)
	}
}

func TestCheckPlayersGivesTheLastAnswer(t *testing.T) {
	var (
		mu sync.Mutex
		request, body string
	)

	o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)

		mu.Lock()

		request = r.Method + " " + r.URL.String() + " " + r.Header.Get("Authorization")
		body = string(b)

		mu.Unlock()
		// never-sent isn't one of the tickets asked about
		io.WriteString(w, "OK\nb-2\nnever-sent")
	})

	expectAnswer(t, check("7", `["a_1","b-2","c3"]`), http.StatusOK, "OK")
	waitForAnswer(t, o)
	expectAnswer(t, check("7", `["a_1","b-2","c3"]`), http.StatusOK, "OK\nb-2")
	waitForAnswer(t, o)
	expectAnswer(t, check("7", `["a_1", "c3"]`), http.StatusOK, "OK")
	waitForAnswer(t, o)
	mu.Lock()

	defer mu.Unlock()

	if want := "POST /api/game/checkplayers?placeId=7 Bearer " + testKey; request != want || body != `["a_1","c3"]` {
		t.Errorf("the Site was asked %q with %q, want %q", request, body, want)
	}
}

func TestCheckPlayersNeverWaitsForTheSite(t *testing.T) {
	var asked atomic.Int32

	release := make(chan struct{})
	o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		<-release
		io.WriteString(w, "OK\na")
	})

	for range 5 {
		start := time.Now()

		expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK")

		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Errorf("a slow Site held the reply up for %s", elapsed)
		}
	}

	close(release)
	waitForAnswer(t, o)

	if n := asked.Load(); n != 1 {
		t.Errorf("the Site was asked %d times at once, want 1", n)
	}

	expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK\na")
	waitForAnswer(t, o)
}

func TestCheckPlayersRemovesNobodyAfterAFailure(t *testing.T) {
	for name, fail := range map[string]http.HandlerFunc{
		"an older Site": http.NotFound,
		"a refusal": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "NO", http.StatusForbidden)
		},
		"a page": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "<html>\na")
		},
		"an endless answer": func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "OK\na\n"+strings.Repeat("x", maxCheckBytes))
		},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32

			// one good answer first, which must not outlive the failure
			o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
				if asked.Add(1) == 1 {
					io.WriteString(w, "OK\na")
					return
				}

				fail(w, r)
			})

			check("7", `["a"]`)
			waitForAnswer(t, o)
			expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK\na")
			waitForAnswer(t, o)
			expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK")
			waitForAnswer(t, o)
		})
	}
}

func TestCheckPlayersStateEndsWithItsGameserver(t *testing.T) {
	o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "OK\na")
	})

	check("7", `["a"]`)
	waitForAnswer(t, o)

	old, _ := o.gameserverByID(7)

	o.removeServer(7, old)
	expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK")
	o.registerServer(7, newGameserver(7, engineRCC, &udpRelay{}))
	expectAnswer(t, check("7", `["a"]`), http.StatusOK, "OK")
	waitForAnswer(t, o)
}

func TestCheckPlayersRefusesBadRequests(t *testing.T) {
	var asked atomic.Int32

	o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
	})

	for name, body := range map[string]string{
		"empty": "",
		"lines": "a\nb",
		"not an array": `{"a":"b"}`,
		"not strings": "[1]",
		"an empty ticket": `["a",""]`,
		"a bad character": `["a","b&c"]`,
		"a line break": `["a\nb"]`,
		"a long ticket": ticketArray(strings.Repeat("a", 65)),
		"too many tickets": ticketArray(slices.Repeat([]string{"a"}, maxCheckTickets+1)...),
		"too many bytes": `["a"]` + strings.Repeat(" ", maxCheckBytes),
	} {
		t.Run(name, func(t *testing.T) {
			expectAnswer(t, check("7", body), http.StatusBadRequest, "NO")
		})
	}

	if rec := check("8", `["a"]`); rec.Code != http.StatusNotFound {
		t.Errorf("another place's token = %d, want 404", rec.Code)
	}

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/checkplayers/7/wrong", "", `["a"]`); rec.Code != http.StatusNotFound {
		t.Errorf("a wrong token = %d, want 404", rec.Code)
	}

	if n := asked.Load(); n != 0 {
		t.Errorf("refused checks reached the Site %d times", n)
	}
}

func TestCheckPlayersAcceptsAFullGzippedRequest(t *testing.T) {
	o, check := checkSite(t, func(w http.ResponseWriter, r *http.Request) {
		var tickets []string

		if err := json.NewDecoder(r.Body).Decode(&tickets); err != nil {
			t.Error(err)
		}

		io.WriteString(w, "OK\n"+strings.Join(tickets, "\n"))
	})
	tickets := slices.Repeat([]string{strings.Repeat("a", 64)}, maxCheckTickets)

	var zipped bytes.Buffer

	zw := gzip.NewWriter(&zipped)

	io.WriteString(zw, ticketArray(tickets...))
	zw.Close()

	expectAnswer(t, check("7", zipped.String()), http.StatusOK, "OK")
	waitForAnswer(t, o)
	expectAnswer(t, check("7", ticketArray(tickets...)), http.StatusOK, "OK\n"+strings.Join(tickets, "\n"))
	waitForAnswer(t, o)
}

// runs the real host script against a mock engine, when there is a lune to run it with
func TestHostScriptRemovesPlayers(t *testing.T) {
	if err := exec.Command("lune", "--version").Run(); err != nil {
		t.Skipf("lune is not available: %v", err)
	}

	script := hostScriptFor(config{
		Domain: "mercs.dev",
	}, serveLoadscript, 42, "tok")
	path := filepath.Join(t.TempDir(), "host.luau")

	if err := os.WriteFile(path, []byte(mockEngine+script), 0o600); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command("lune", "run", path).CombinedOutput(); err != nil {
		t.Errorf("the host script failed: %v\n%s", err, out)
	}
}
