package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type retiringBody struct {
	io.Reader

	onRead func()
}

func TestPersistenceAdapter(t *testing.T) {
	o := testOrbiter(t)
	token := strings.Repeat("a", 32)
	rcc := o.startStore(42, false)
	studio := o.startStore(43, true)
	rcc.token, studio.token = token, token
	o.pingTokens[hostPingKey(42)] = strings.Repeat("b", 32)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/persistence/close" {
			return
		}

		if r.Header.Get(launchHeader) == "" {
			t.Error("missing launch")
		}

		if r.Header.Get("Authorization") != "Bearer "+testKey || r.Method != "POST" || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("not an authenticated server request")
		}

		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.String(), token) || strings.Contains(string(body), token) {
			t.Error("leaked job token")
		}

		switch r.URL.Path {
		case "/persistence/get":
			if r.URL.Query().Get("placeId") != "43" || strings.Join(r.URL.Query()["keys"], ",") != "one,two" {
				t.Error("legacy batch keys were not preserved")
			}
		case "/persistence/set":
			if r.URL.Query().Get("placeId") != "42" || string(body) != "value=5&expectedValue=" {
				t.Error("conditional form changed")
			}
		default:
			t.Errorf("unexpected forwarded path %s", r.URL.Path)
		}

		io.WriteString(w, `{"data":"5"}`)
	}))

	defer site.Close()

	o.cfg.SiteURL = site.URL
	mux := o.loopbackMux()
	check := func(method, url, body string, status int) {
		t.Helper()

		w := httptest.NewRecorder()

		mux.ServeHTTP(w, httptest.NewRequest(method, url, strings.NewReader(body)))

		if w.Code != status || status == 200 && w.Body.String() != `{"data":"5"}` {
			t.Errorf("%s returned %d %s", url, w.Code, w.Body.String())
		}
	}
	form := "job=" + token + "&value=5&expectedValue="

	check("POST", "/persistence/set?placeId=42", form, 200)
	check("POST", "/persistence/set?placeId=43", form, 404)
	check("POST", "/persistence/set?placeId=42&placeId=43", form, 400)
	check("POST", "/persistence/set?placeId=42", "value=5", 404)
	check("POST", "/persistence/other?placeId=42", form, 404)

	path := "/studio/" + token + "/persistence/get?placeId=43&type=standard&scope=universe&target="

	check("GET", path+"&keys=http://"+loopbackAddr+path+"&keys=one&keys=two", "", 200)
	check("GET", strings.Replace(path, "43", "42", 1), "", 404)
	check("POST", "/persistence/set?placeId=42", "job="+strings.Repeat("b", 32)+"&value=5", 404)
	o.stopStore(43, studio)
	o.stopStore(42, rcc)
	check("GET", path+"&keys=one", "", 404)
	check("POST", "/persistence/set?placeId=42", form, 404)
}

func TestStoreReadTimeoutAndBudget(t *testing.T) {
	o := testOrbiter(t)
	o.storeReadTimeout = 100 * time.Millisecond
	job := o.startStore(42, false)

	if !job.charge(128<<20) || job.charge(1) || !o.startStore(43, true).charge(1) {
		t.Fatal("place byte budget")
	}

	server := httptest.NewServer(o.loopbackMux())

	defer server.Close()

	for _, prefix := range []string{"job=", "job=" + job.token + "&"} {
		reader, writer := io.Pipe()

		go func() {
			writer.Write([]byte(prefix))
		}()

		req, _ := http.NewRequest("POST", server.URL+"/persistence/set?placeId=42", reader)
		client := &http.Client{
			Timeout: 3 * time.Second,
		}
		res, err := client.Do(req)

		writer.Close()

		if err != nil {
			t.Fatal(err)
		}

		res.Body.Close()

		if res.StatusCode != 404 && res.StatusCode != 413 {
			t.Fatalf("stalled read returned %d", res.StatusCode)
		}
	}
}

func TestStoreRotationWhileReading(t *testing.T) {
	o := testOrbiter(t)

	var forwarded atomic.Int32

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/persistence/close" {
			forwarded.Add(1)
		}
	}))

	defer site.Close()

	o.cfg.SiteURL = site.URL

	for _, studio := range []bool{false, true} {
		old := o.startStore(42, studio)
		if o.storeFor(42, !studio, old.token) != nil || o.pingTokenMatches(hostPingKey(42), old.token) {
			t.Fatal("cross-purpose credential")
		}

		path := "/persistence/set?placeId=42"
		prefix := "job=" + old.token + "&"

		if studio {
			path = "/studio/" + old.token + path
			prefix = ""
		}

		body := &retiringBody{
			Reader: strings.NewReader("value=1"),
			onRead: func() {
				o.stopStore(42, old)
				o.startStore(42, studio)
			},
		}
		w := httptest.NewRecorder()

		o.loopbackMux().ServeHTTP(w, httptest.NewRequest("POST", path, io.MultiReader(strings.NewReader(prefix), body)))

		if w.Code != 404 || forwarded.Load() != 0 {
			t.Fatal("retired write reached Site")
		}
	}
}

func TestStoreShutdown(t *testing.T) {
	o := testOrbiter(t)

	var closed atomic.Int32

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("retirement must use a non-form POST to reach the Site handler")
			w.WriteHeader(http.StatusForbidden)

			return
		}

		if r.URL.Path == "/persistence/close" && r.Header.Get(launchHeader) != "" && r.Header.Get("Authorization") == "Bearer "+testKey {
			closed.Add(1)
		}
	}))

	defer site.Close()

	o.cfg.SiteURL = site.URL
	a, b := o.startStore(42, true), o.startStore(43, false)

	o.shutdown()

	if a.ctx.Err() == nil || b.ctx.Err() == nil || closed.Load() != 2 || len(o.stores) != 0 {
		t.Fatal("store survived shutdown")
	}
}

func TestStudioSettingsProtectExistingInstalls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ClientSettings", "ClientAppSettings.json")

	if err := quietStudioStores(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(`{"FLogDataStore":"8","keep":42}`), 0o600); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if err := quietStudioStores(dir); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), `"FLogDataStore": "0"`) || !strings.Contains(string(raw), `"keep": 42`) {
		t.Fatal("unsafe settings")
	}
}

func (b *retiringBody) Read(p []byte) (int, error) {
	if b.onRead != nil {
		b.onRead()

		b.onRead = nil
	}

	return b.Reader.Read(p)
}
