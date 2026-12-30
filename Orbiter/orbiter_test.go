package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const testKey = "0123456789abcdef-long"

func TestHostJobSOAPDoesNotRescanScript(t *testing.T) {
	o := &orbiter{
		pool: {
			expiration: "300",
		},
	}
	soap := o.hostJobSOAP(42, "tok", "print(_TASK_ID, _EXPIRATION, _HOST_SCRIPT)")

	if !strings.Contains(soap, "<ns1:id>42</ns1:id>") {
		t.Errorf("host SOAP does not carry the job id:\n%s", soap)
	}

	if !strings.Contains(soap, "<ns1:expirationInSeconds>300</ns1:expirationInSeconds>") {
		t.Errorf("host SOAP does not carry the expiration:\n%s", soap)
	}

	// the only copies of any placeholder are the ones that came in with the script
	for _, p := range []string{"_TASK_ID", "_EXPIRATION", "_HOST_SCRIPT"} {
		if n := strings.Count(soap, p); n != 1 {
			t.Errorf("host SOAP holds %d copies of %s, want the script's one only", n, p)
		}
	}

	if strings.Contains(soap, "_PING_URL") {
		t.Errorf("host SOAP still holds the epilogue's _PING_URL:\n%s", soap)
	}

	if !strings.Contains(soap, "http://127.0.0.1:64990/hostping/42/tok") {
		t.Errorf("host SOAP does not carry the hostping URL:\n%s", soap)
	}
}

func TestIDToPortAndRelayOffset(t *testing.T) {
	if got := idToPort(1); got != 10_001 {
		t.Errorf("idToPort(1) = %d", got)
	}

	if got := idToPort(25_000 + 7); got != 10_007 {
		t.Errorf("ids wrap at proxyOffset: idToPort = %d", got)
	}
}

func TestKeyMatches(t *testing.T) {
	cases := []struct {
		name, key, header string
		want bool
	}{
		{
			name: "correct bearer",
			key: testKey,
			header: "Bearer " + testKey,
			want: true,
		},
		{
			name: "wrong bearer",
			key: testKey,
			header: "Bearer nope",
			want: false,
		},
		{
			name: "no header",
			key: testKey,
			header: "",
			want: false,
		},
		{
			name: "no Bearer prefix",
			key: testKey,
			header: testKey,
			want: false,
		},
		{
			name: "unset key matches nothing",
			key: "",
			header: "Bearer ",
			want: false,
		},
		{
			name: "unset key vs empty bearer",
			key: "",
			header: "Bearer",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)

			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}

			if got := keyMatches(req, tc.key); got != tc.want {
				t.Fatalf("keyMatches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRenderIDValidation(t *testing.T) {
	good := []string{"a", "abc-_123", strings.Repeat("x", 64)}
	bad := []string{"", "a/b", "a.b", "a b", strings.Repeat("x", 65)}

	for _, id := range good {
		if !renderIDPattern.MatchString(id) {
			t.Errorf("%q rejected, want accepted", id)
		}
	}

	for _, id := range bad {
		if renderIDPattern.MatchString(id) {
			t.Errorf("%q accepted, want rejected", id)
		}
	}
}

func TestRenderPingTokenIsAddedAndRequired(t *testing.T) {
	const script string = `Render("http://127.0.0.1:64990/ping/12")`

	if _, ok := withRenderPingToken(script, "1", "tok"); ok {
		t.Errorf("render 1 matched render 12's callback URL")
	}

	got, ok := withRenderPingToken(script, "12", "tok")
	if !ok || got != `Render("http://127.0.0.1:64990/ping/12/tok")` {
		t.Errorf("withRenderPingToken = %q, %v", got, ok)
	}
}

func TestStopIsOnceAndNeverReopens(t *testing.T) {
	s := newGameserver(9, engineRCC, {})

	var calls int

	s.stopFn = func() error {
		calls++

		return nil
	}

	s.stop()
	s.stop()

	if calls != 1 {
		t.Errorf("stopFn ran %d times, want 1", calls)
	}

	if s.setStatus(Running) {
		t.Errorf("a closed server reopened")
	}

	if s.status() != Closed {
		t.Errorf("status = %d, want Closed", s.status())
	}

	select {
	case <-s.done:
	default:
		t.Errorf("done was not closed")
	}
}

func TestStopWaitsForAStopInProgress(t *testing.T) {
	s := newGameserver(9, engineRCC, {})
	stopping := make(chan struct{})
	s.stopFn = func() error {
		close(stopping)
		time.Sleep(50 * time.Millisecond)

		return nil
	}

	go s.stop()

	<-stopping
	s.stop()

	select {
	case <-s.done:
	default:
		t.Error("a second stop returned before the server had stopped")
	}
}

func TestWatchWakesOnChange(t *testing.T) {
	s := newGameserver(10, engineStudio, {})
	_, changed := s.watch()

	go func() {
		time.Sleep(10 * time.Millisecond)
		s.setStatus(Running)
	}()

	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("watcher was not woken by the change")
	}
}

// captureStdout returns what f prints
func captureStdout(t *testing.T, f func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stdout
	os.Stdout = w

	defer func() {
		os.Stdout = old
	}()

	f()
	w.Close()

	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}

	return string(out)
}

// serve sends a request through a handler and returns the recorder
func serve(h http.Handler, method, path, bearer string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(""))

	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	return rec
}

// startSite stands in for the Site's serve route, holding each reply until release is closed
func startSite(t *testing.T, release <-chan struct{}) (site *httptest.Server, requested <-chan struct{}) {
	t.Helper()

	reached := make(chan struct{}, 1)
	site = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached <- {}

		<-release
		w.Write([]byte(serveLoadscript))
	}))

	t.Cleanup(site.Close)

	return site, reached
}

func testOrbiter(t *testing.T) *orbiter {
	t.Helper()

	cfg := config{
		Key: testKey,
		Domain: "mercs.dev",
		SiteURL: "http://site.invalid",
		MaxJobsPerRCC: 3,
		RCCBasePort: 64_989,
		DefaultEngine: engineRCC,
		RCCSpawn: modeDirect,
	}

	return newOrbiter(cfg, "version")
}

func TestApplyStatusClosedAndUnoccupiedStop(t *testing.T) {
	o := testOrbiter(t)

	for _, status := range []string{"Closed", "Unoccupied"} {
		s := newGameserver(10, engineRCC, {})

		o.applyStatus(s, {status})

		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not stop the server", status)
		}

		if s.status() != Closed {
			t.Errorf("%s left the server at %d, want Closed", status, s.status())
		}
	}
}

func TestApplyStatusDrivesState(t *testing.T) {
	o := testOrbiter(t)
	s := newGameserver(9, engineRCC, {})

	if !s.lastPushTime().IsZero() {
		t.Fatalf("a fresh gameserver already has a push time")
	}

	o.applyStatus(s, {"Heartbeat"})

	if s.status() != Starting {
		t.Errorf("a heartbeat moved the server to %d, want Starting", s.status())
	}

	if since := time.Since(s.lastPushTime()); since < 0 || since > 2*time.Second {
		t.Errorf("a heartbeat did not record the push time (since = %v)", since)
	}

	o.applyStatus(s, {"Ready"})

	if s.status() != Running {
		t.Errorf("Ready left the server at %d, want Running", s.status())
	}

	o.applyStatus(s, {"Ready"})

	if s.status() != Running {
		t.Errorf("a second Ready moved the server to %d, want Running", s.status())
	}

	o.applyStatus(s, {"PlayerAdded", "123"})

	if s.status() != Running {
		t.Errorf("a player joining moved the server to %d, want Running", s.status())
	}
}

func TestCloseUnknownGameserverIsNoContent(t *testing.T) {
	if rec := serve(testOrbiter(t).privateMux(), "DELETE", "/gameserver/42", testKey); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE unknown = %d, want 204", rec.Code)
	}
}

func TestCloseWhileStartingStopsTheServer(t *testing.T) {
	var (
		mu sync.Mutex
		actions []string
	)

	pool, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		mu.Lock()

		actions = append(actions, strings.TrimPrefix(call.action, "http://roblox.com/"))

		mu.Unlock()
		if call.action == "http://roblox.com/CloseJob" {
			w.Write([]byte(closeReply))
			return
		}
		w.Write([]byte("ok"))
	})
	inst.kind = "host"
	release := make(chan struct{})
	site, requested := startSite(t, release)
	o := testOrbiter(t)
	o.pool = pool
	o.cfg.SiteURL = site.URL
	started := make(chan *httptest.ResponseRecorder, 1)

	go func() {
		started <- serve(o.privateMux(), "PUT", "/gameserver/24001?engine=rcc", testKey)
	}()

	<-requested

	if rec := serve(o.privateMux(), "DELETE", "/gameserver/24001", testKey); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE during a start = %d, want 204", rec.Code)
	}

	// the close must not be undone by a second start joining the one being closed
	if rec := serve(o.privateMux(), "PUT", "/gameserver/24001?engine=rcc", testKey); rec.Code != http.StatusConflict {
		t.Errorf("PUT while closing = %d, want 409", rec.Code)
	}

	close(release)

	if rec := <-started; rec.Code != http.StatusConflict {
		t.Errorf("PUT closed during its start = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}

	if server, start := o.streamServer(24_001); server != nil || start != nil {
		t.Errorf("a server closed during its start is still tracked")
	}

	mu.Lock()

	defer mu.Unlock()

	if got := strings.Join(actions, ","); got != "OpenJobEx,CloseJob" {
		t.Errorf("RCC calls = %s, want the job opened then closed", got)
	}
}

func TestConcurrentPortCollidingStartsClaimOnce(t *testing.T) {
	for range 200 {
		o := testOrbiter(t)
		results := make(chan bool, 2)

		for _, id := range []int{9, 25_009} {
			go func() {
				claimed, _ := o.reserveStart(id)
				results <- claimed
			}()
		}

		if first, second := <-results, <-results; first == second {
			t.Fatalf("colliding starts claimed = %v and %v, want exactly one", first, second)
		}
	}
}

func TestDeferredStatusIsAppliedOnRegister(t *testing.T) {
	o := testOrbiter(t)
	if o.deferOrGet(13, {"Ready"}); len(o.pending[13]) != 0 {
		t.Errorf("a status was held for a place that isn't starting")
	}

	o.reserveStart(12)

	if got := o.deferOrGet(12, {"Ready"}); got != nil {
		t.Fatalf("deferOrGet found a server that isn't there")
	}

	s := newGameserver(12, engineRCC, {})

	if deferred, _ := o.registerServer(12, s); len(deferred) != 1 || deferred[0][0] != "Ready" {
		t.Fatalf("deferred = %v, want the Ready status", deferred)
	}

	if o.deferOrGet(12, {"Ready"}) != s {
		t.Errorf("a registered server wasn't returned")
	}
}

func TestFetchServeScriptRejectsOversizedBody(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("x", maxScriptBytes+1)))
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL

	if _, err := o.fetchServeScriptForMap(4, "", {
		launch: "launch",
	}); err == nil || !strings.Contains(err.Error(), "exceeds 8 MiB") {
		t.Fatalf("fetchServeScript error = %v, want oversized script error", err)
	}
}

func TestFetchServeScriptSendsKeyAndFailsOnError(t *testing.T) {
	var gotAuth, gotPath string

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path

		if r.URL.Path == "/game/4/serve" {
			w.Write([]byte(`local url = "https://" .. "mercs.dev"`))
			return
		}

		http.Error(w, "no", http.StatusForbidden)
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL

	body, err := o.fetchServeScriptForMap(4, "", {
		launch: "launch",
	})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(string(body), "mercs.dev") {
		t.Errorf("body = %q", body)
	}

	if gotAuth != "Bearer "+testKey || gotPath != "/game/4/serve" {
		t.Errorf("request = (%q, %q)", gotAuth, gotPath)
	}

	if _, err := o.fetchServeScriptForMap(5, "", {
		launch: "launch",
	}); err == nil {
		t.Errorf("a 403 from the Site was not an error")
	}
}

func TestGameserverIDMustBePositive(t *testing.T) {
	o := testOrbiter(t)

	for _, id := range []string{"0", "-3", "abc"} {
		if rec := serve(o.privateMux(), "DELETE", "/gameserver/"+id, testKey); rec.Code != http.StatusBadRequest {
			t.Errorf("DELETE /gameserver/%s = %d, want 400", id, rec.Code)
		}
	}
}

func TestHostPingDefersWhenNoServerYet(t *testing.T) {
	o := testOrbiter(t)

	o.reserveStart(31)

	token, _ := o.issuePingToken(hostPingKey(31))
	req := httptest.NewRequest("POST", "/hostping/31/"+token, strings.NewReader("Loaded\n"))
	rec := httptest.NewRecorder()

	// through the mux, so the place id is in the path. The server isn't registered, so the status is held for it
	o.loopbackMux().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("hostping = %d, want 200", rec.Code)
	}

	if len(o.pending[31]) != 1 {
		t.Errorf("pending = %v, want the Loaded status held", o.pending[31])
	}
}

func TestHostPingRejectsUnknownStatus(t *testing.T) {
	o := testOrbiter(t)
	token, _ := o.issuePingToken(hostPingKey(5))
	rec := serve(o.loopbackMux(), "POST", "/hostping/5/"+token, "")
	// an empty body is an empty status, which is unknown
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("hostping with no status = %d, want 400", rec.Code)
	}
}

func TestListOmitsClosedAndProxyField(t *testing.T) {
	o := testOrbiter(t)
	open := newGameserver(3, engineRCC, {})

	open.setStatus(Running)

	o.servers[3] = open
	closed := newGameserver(4, engineRCC, {})

	closed.setStatus(Closed)

	o.servers[4] = closed
	rec := serve(o.privateMux(), "GET", "/gameservers", testKey)

	if rec.Code != http.StatusOK {
		t.Fatalf("list = %d", rec.Code)
	}

	raw := rec.Body.Bytes()

	var pairs [][]json.RawMessage

	if err := json.Unmarshal(raw, &pairs); err != nil {
		t.Fatalf("list is not [[id, info]...]: %v (%s)", err, raw)
	}

	if len(pairs) != 1 {
		t.Fatalf("got %d entries, want only the running place: %s", len(pairs), raw)
	}

	var id int
	if err := json.Unmarshal(pairs[0][0], &id); err != nil || id != 3 {
		t.Fatalf("id = %s, want 3", pairs[0][0])
	}

	var info map[string]json.RawMessage

	if err := json.Unmarshal(pairs[0][1], &info); err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"pid", "startTime", "status"} {
		if _, ok := info[key]; !ok {
			t.Errorf("info lacks %q: %s", key, pairs[0][1])
		}
	}

	if _, ok := info["Proxy"]; ok {
		t.Errorf("the list leaks the relay: %s", pairs[0][1])
	}

	if string(info["status"]) != "2" {
		t.Errorf("status = %s, want 2 (running)", info["status"])
	}
}

func TestListeningSplitStaysSeparate(t *testing.T) {
	o := testOrbiter(t)

	// the Site's routes are not reachable from the loopback or public listeners
	if rec := serve(o.loopbackMux(), "POST", "/render/r1", testKey); rec.Code == http.StatusAccepted {
		t.Errorf("loopback served a Site route")
	}

	if rec := serve(o.loopbackMux(), "GET", "/gameservers", testKey); rec.Code == http.StatusOK {
		t.Errorf("loopback served the gameserver list")
	}

	if rec := serve(o.publicMux(), "GET", "/gameservers", ""); rec.Code == http.StatusOK {
		t.Errorf("public served the gameserver list")
	}

	if rec := serve(o.publicMux(), "POST", "/ping/r1", ""); rec.Code == http.StatusOK {
		t.Errorf("public served the render callback")
	}

	if rec := serve(o.privateMux(), "POST", "/ping/r1", testKey); rec.Code == http.StatusOK {
		t.Errorf("the Site listener served the render callback")
	}

	if rec := serve(o.privateMux(), "GET", "/serve/5", testKey); rec.Code == http.StatusOK {
		t.Errorf("the Site listener served a serve script")
	}
}

func TestLogsKeepRequestTextOnOneLine(t *testing.T) {
	if out := captureStdout(t, func() {
		o := testOrbiter(t)

		serve(o.privateMux(), "GET", "/render/x%0A2026-01-01%20forged", "wrong")
		serve(o.privateMux(), "DELETE", "/gameserver/x%0A2026-01-01%20forged", "wrong")
		o.applyStatus(newGameserver(1, engineRCC, {}), {"PlayerAdded", "5\r2026-01-01 forged"})
	}); strings.Contains(out, "\n2026-01-01 forged") || strings.Contains(out, "\r") {
		t.Errorf("request text forged a log line:\n%q", out)
	}
}

func TestLoopbackDoesNotServeStudioScripts(t *testing.T) {
	if rec := serve(testOrbiter(t).loopbackMux(), "GET", "/serve/8?t=wrong", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("serve route returned %d, want 404", rec.Code)
	}
}

func TestPingsNeedTheJobsCurrentToken(t *testing.T) {
	o := testOrbiter(t)

	o.reserveStart(7)

	old, _ := o.issuePingToken(hostPingKey(7))
	current, _ := o.issuePingToken(hostPingKey(7))
	other, _ := o.issuePingToken(hostPingKey(8))

	for _, path := range []string{
		"/hostping/7",
		"/hostping/7/",
		"/hostping/7/" + old,
		"/hostping/7/" + other,
		"/ping/r1/" + current,
	} {
		if rec := serveBody(o.loopbackMux(), http.MethodPost, path, "", "Loaded"); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want it refused", path, rec.Code)
		}
	}

	if len(o.pending[7]) != 0 {
		t.Errorf("a refused ping still held a status: %v", o.pending[7])
	}

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/hostping/7/"+current, "", "Loaded"); rec.Code != http.StatusOK {
		t.Errorf("ping with the current token = %d, want 200", rec.Code)
	}
}

func TestPrivateRoutesNeedTheKey(t *testing.T) {
	o := testOrbiter(t)
	mux := o.privateMux()

	for _, route := range []struct {
		method, path string
	}{
		{
			method: "POST",
			path: "/render/r1",
		},
		{
			method: "GET",
			path: "/gameservers",
		},
		{
			method: "PUT",
			path: "/gameserver/5",
		},
		{
			method: "DELETE",
			path: "/gameserver/5",
		},
		{
			method: "DELETE",
			path: "/gameserver/5/drain",
		},
	} {
		if rec := serve(mux, route.method, route.path, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a bearer = %d, want 401", route.method, route.path, rec.Code)
		}

		if rec := serve(mux, route.method, route.path, "wrong-but-long-enough-key"); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a wrong bearer = %d, want 401", route.method, route.path, rec.Code)
		}
	}
}

func TestRemoveServerKeepsANewerServer(t *testing.T) {
	o := testOrbiter(t)
	old := newGameserver(20, engineRCC, {})

	o.registerServer(20, old)

	fresh := newGameserver(20, engineRCC, {})

	o.registerServer(20, fresh)
	o.removeServer(20, old)

	if o.servers[20] != fresh {
		t.Errorf("removing an old server dropped the new one")
	}
}

func TestReserveStartClaimsOnce(t *testing.T) {
	o := testOrbiter(t)

	if claimed, _ := o.reserveStart(5); !claimed {
		t.Fatalf("first reserveStart(5) = false, want the claim")
	}

	if claimed, _ := o.reserveStart(5); claimed {
		t.Errorf("second reserveStart(5) = true while the first start is in flight")
	}

	o.abandonStart(5)

	if claimed, _ := o.reserveStart(5); !claimed {
		t.Errorf("reserveStart after abandonStart = false, want the claim again")
	}

	o.abandonStart(5)

	running := newGameserver(6, engineRCC, {})

	running.setStatus(Running)
	o.registerServer(6, running)

	if claimed, _ := o.reserveStart(6); claimed {
		t.Errorf("reserveStart claimed a place that is already running")
	}

	closed := newGameserver(7, engineRCC, {})

	closed.stop()
	o.registerServer(7, closed)

	if claimed, _ := o.reserveStart(7); !claimed {
		t.Errorf("reserveStart refused a place whose last server has closed")
	}
}

func TestShutdownDuringAStudioStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix sleep child process")
	}

	t.Run("before it launches", func(t *testing.T) {
		o := testOrbiter(t)
		cmd := exec.Command("sleep", "30")

		o.reserveStart(4)
		o.shutdown()

		if err := o.launchStudio(4, cmd); !errors.Is(err, errClosedWhileStarting) || cmd.Process != nil {
			t.Errorf("launchStudio after shutdown = %v, want errClosedWhileStarting and no process", err)
		}
	})
	t.Run("before it registers", func(t *testing.T) {
		o := testOrbiter(t)
		cmd := exec.Command("sleep", "30")

		o.reserveStart(4)

		if err := o.launchStudio(4, cmd); err != nil {
			t.Fatal(err)
		}

		o.shutdown()

		start := time.Now()

		cmd.Wait()

		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("shutdown left Studio running for %s", elapsed)
		}
	})
}

func TestShutdownRefusesStarts(t *testing.T) {
	o := testOrbiter(t)

	o.shutdown()

	if claimed, err := o.reserveStart(4); claimed || err == nil {
		t.Errorf("reserveStart after shutdown = %v, %v, want a refusal", claimed, err)
	}
}

func TestShutdownStopsStudio(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a Unix sleep child process")
	}

	cmd := exec.Command("sleep", "30")

	if err := cmd.Start(); err != nil {
		t.Skipf("cannot start sleep: %v", err)
	}

	o := testOrbiter(t)
	s := newGameserver(3, engineStudio, {})
	s.cmd = cmd

	o.registerServer(3, s)
	o.shutdown()

	exited := make(chan struct{})

	go func() {
		cmd.Wait()
		close(exited)
	}()

	select {
	case <-exited:
	case <-time.After(3 * time.Second):
		cmd.Process.Kill()
		t.Error("shutdown left Studio running")
	}
}

func TestStartRejectsPortCollidingGameserver(t *testing.T) {
	o := testOrbiter(t)
	running := newGameserver(5, engineRCC, {})

	running.setStatus(Running)
	o.registerServer(5, running)

	if rec := serve(o.privateMux(), "PUT", "/gameserver/25005?engine=studio", testKey); rec.Code != http.StatusConflict {
		t.Fatalf("PUT for a port-colliding id = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}

	if _, exists := o.servers[25_005]; exists {
		t.Errorf("a port-colliding start registered a gameserver")
	}

	o2 := testOrbiter(t)

	o2.reserveStart(7)

	if rec := serve(o2.privateMux(), "PUT", "/gameserver/25007?engine=studio", testKey); rec.Code != http.StatusConflict {
		t.Fatalf("PUT colliding with a starting id = %d, want 409; body: %s", rec.Code, rec.Body.String())
	}
}

func TestStartRejectsUnknownEngine(t *testing.T) {
	if rec := serve(testOrbiter(t).privateMux(), "PUT", "/gameserver/7?engine=roblox", testKey); rec.Code != http.StatusBadRequest {
		t.Fatalf("PUT with a bad engine = %d, want 400", rec.Code)
	}
}

func TestStartRunningGameserverIsAccepted(t *testing.T) {
	o := testOrbiter(t)
	running := newGameserver(7, engineRCC, {})

	running.setStatus(Running)

	o.servers[7] = running

	if rec := serve(o.privateMux(), "PUT", "/gameserver/7?engine=studio", testKey); rec.Code != http.StatusAccepted {
		t.Fatalf("PUT on a running place = %d, want 202", rec.Code)
	}

	if o.servers[7] != running {
		t.Errorf("a start on a running place replaced its server")
	}
}

// a closing server holds its relay port and job id until RCC has answered the close
func TestStartWaitsForTheClosingServer(t *testing.T) {
	pool, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if strings.HasSuffix(call.action, "CloseJob") {
			time.Sleep(300 * time.Millisecond)
			w.Write([]byte(closeReply))
			return
		}

		w.Write([]byte("ok"))
	})
	inst.kind = "host"
	inst.jobs["other"] = {
		id: "other",
		kind: "host",
	}
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(serveLoadscript))
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.pool = pool
	o.cfg.SiteURL = site.URL

	if rec := serve(o.privateMux(), "PUT", "/gameserver/24002?engine=rcc", testKey); rec.Code != http.StatusAccepted {
		t.Fatalf("first start = %d; %s", rec.Code, rec.Body)
	}

	server, _ := o.gameserverByID(24_002)

	go server.stop()

	waitFor(t, "the close", func() bool {
		return server.status() == Closed
	})

	if rec := serve(o.privateMux(), "PUT", "/gameserver/24002?engine=rcc", testKey); rec.Code != http.StatusAccepted {
		t.Errorf("start during teardown = %d; %s", rec.Code, rec.Body)
	}

	serve(o.privateMux(), "DELETE", "/gameserver/24002", testKey)
}

func TestStatusIsHeldForANewStartOverAClosedServer(t *testing.T) {
	o := testOrbiter(t)
	old := newGameserver(8, engineRCC, {})

	o.registerServer(8, old)
	old.setStatus(Closed)
	o.reserveStart(8)

	if s := o.deferOrGet(8, {"Ready"}); s != nil || len(o.pending[8]) != 1 {
		t.Errorf("the new start's Ready status went to the closed server")
	}
}

func TestStreamOfClaimedStart(t *testing.T) {
	for _, tc := range []struct {
		name string
		finish func(*orbiter, int)
		want string
	}{
		{
			name: "registered",
			finish: func(o *orbiter, id int) {
				s := newGameserver(id, engineRCC, {})

				o.registerServer(id, s)
				s.setStatus(Running)
			},
			want: "data: 2\n\n",
		},
		{
			name: "failed",
			finish: func(o *orbiter, id int) {
				o.abandonStart(id)
			},
			want: "data: 0\n\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOrbiter(t)

			o.reserveStart(13)

			srv := httptest.NewServer(o.publicMux())

			defer srv.Close()

			client := srv.Client()
			client.Timeout = 3 * time.Second

			res, err := client.Get(srv.URL + "/13")
			if err != nil {
				t.Fatal(err)
			}

			defer res.Body.Close()

			if res.StatusCode != http.StatusOK {
				t.Fatalf("GET /13 = %d, want 200", res.StatusCode)
			}

			body := bufio.NewReader(res.Body)

			if line, err := body.ReadString('\n'); err != nil || line != "data: 1\n" {
				t.Fatalf("first status = %q, %v, want Starting", line, err)
			}

			if _, err := body.ReadString('\n'); err != nil {
				t.Fatal(err)
			}

			tc.finish(o, 13)

			remaining, err := io.ReadAll(body)
			if err != nil || string(remaining) != tc.want {
				t.Errorf("remaining statuses = %q, %v, want %q", remaining, err, tc.want)
			}
		})
	}
}

func TestStreamRouteEmitsUntilRunning(t *testing.T) {
	o := testOrbiter(t)
	s := newGameserver(11, engineRCC, {})

	o.registerServer(11, s)

	req := httptest.NewRequest(http.MethodGet, "/11", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})

	go func() {
		o.publicMux().ServeHTTP(rec, req)
		close(done)
	}()

	// let the stream emit Starting, then move the server on
	time.Sleep(50 * time.Millisecond)
	s.setStatus(Running)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the stream did not end once the server was running")
	}

	body := rec.Body.String()
	if !strings.Contains(body, "data: 1") {
		t.Errorf("stream body = %q, want a Starting event", body)
	}

	if !strings.Contains(body, "data: 2") || strings.Index(body, "data: 2") < strings.Index(body, "data: 1") {
		t.Errorf("stream body = %q, want a Running event after Starting", body)
	}

	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Errorf("stream is missing its public CORS header")
	}

	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type = %q, want text/event-stream", ct)
	}
}

func TestStreamRouteOfRunningServerReturnsAtOnce(t *testing.T) {
	o := testOrbiter(t)
	s := newGameserver(12, engineRCC, {})

	s.setStatus(Running)
	o.registerServer(12, s)

	rec := serve(o.publicMux(), http.MethodGet, "/12", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /12 = %d, want 200", rec.Code)
	}

	if body := rec.Body.String(); !strings.Contains(body, "data: 2") || strings.Contains(body, "data: 1") {
		t.Errorf("stream of a running server = %q, want only its Running event", body)
	}
}

func TestStreamUnknownGameserverIs404Immediately(t *testing.T) {
	o := testOrbiter(t)
	start := time.Now()

	if rec := serve(o.publicMux(), http.MethodGet, "/404", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /404 = %d, want 404", rec.Code)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("unknown stream returned after %s, want immediately", elapsed)
	}
}

func TestUnauthorizedBodyIsJSON(t *testing.T) {
	rec := serve(testOrbiter(t).privateMux(), "GET", "/gameservers", "")

	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil || body["error"] == "" {
		t.Fatalf(`body = %q, want {"error": ...}`, rec.Body.String())
	}

	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content type = %q", ct)
	}
}

// RCC sends its statuses synchronously, so its job can't close until the Unoccupied ping has been answered
func TestUnoccupiedPingIsAnsweredBeforeTheJobCloses(t *testing.T) {
	o := testOrbiter(t)
	answered := make(chan struct{})
	s := newGameserver(6, engineRCC, {})
	s.stopFn = func() error {
		select {
		case <-answered:
			return nil
		case <-time.After(3 * time.Second):
			return errors.New("the ping was still waiting")
		}
	}

	o.registerServer(6, s)

	token, _ := o.issuePingToken(hostPingKey(6))
	start := time.Now()

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/hostping/6/"+token, "", "Unoccupied"); rec.Code != http.StatusOK {
		t.Errorf("Unoccupied ping = %d, want 200", rec.Code)
	}

	close(answered)

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("the ping was answered after %s, want before the job closes", elapsed)
	}

	<-s.done
}
