package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProfileDigest(t *testing.T) {
	compact := []byte(`<Table><Entry><Key>__MercuryProfileReady</Key><Value Type="boolean">true</Value></Entry></Table>`)
	if pretty := bytes.ReplaceAll(compact, []byte("><"), []byte(">\n\t<")); profileDigest(pretty) != profileDigest(compact) || profileDigest([]byte("a b")) == profileDigest([]byte("ab")) {
		t.Fatal("incorrect change detection")
	}
}

func TestProfileDrainDeadline(t *testing.T) {
	o := testOrbiter(t)
	j := o.startStore(42, true)

	j.profiles.lookup("never-replied", "7", true)

	start := time.Now()

	j.profiles.drain(j.ctx, 42, 30*time.Millisecond)

	if time.Since(start) > time.Second {
		t.Fatal("drain exceeded deadline")
	}
}

func profileTestRoot(j *storeJob) string {
	if j.studio {
		return "/studio/" + j.token
	}

	return "/rcc/" + rccProfileToken(j.token)
}

func testProfileAdapter(t *testing.T, studio bool) {
	o := testOrbiter(t)
	job := o.startStore(42, studio)

	var calls atomic.Int32

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if r.Method != "POST" || r.Header.Get(launchHeader) != job.launch || r.Header.Get("Authorization") != "Bearer "+testKey || r.Header.Get("X-Mercury-Player-Ticket") != "testticket" || strings.Contains(r.URL.String(), "testticket") || strings.Contains(r.URL.String(), job.token) || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("invalid profile forwarding")
		}

		switch body, _ := io.ReadAll(r.Body); r.URL.Path {
		case "/persistence/profileLoad":
			if len(body) > 0 {
				t.Error("unexpected load body")
			}
		case "/persistence/profileSave":
			if string(body) != "<Table/>" {
				t.Error("incorrect XML")
			}
		default:
			t.Error("bad profile operation")
		}

		io.WriteString(w, "<Table></Table>")
	}))

	defer site.Close()

	o.cfg.SiteURL = site.URL
	mux := o.loopbackMux()
	url := profileTestRoot(job) + "/persistence/profile?placeId=42&userId=7&ticket=testticket"
	run := func(method, path, encoding string, body io.Reader, status int) {
		t.Helper()

		r := httptest.NewRequest(method, path, body)

		r.Header.Set("Content-Encoding", encoding)

		w := httptest.NewRecorder()

		mux.ServeHTTP(w, r)

		if w.Code != status || status == 200 && (w.Header().Get("Content-Type") != "text/xml" || w.Body.String() != "<Table></Table>") {
			t.Fatalf("unexpected profile response %d, expected %d", w.Code, status)
		}
	}
	compressed := func(data string) io.Reader {
		var b bytes.Buffer

		z := gzip.NewWriter(&b)

		io.WriteString(z, data)
		z.Close()

		return &b
	}

	run("GET", url+"&sequence=0", "", nil, 200)
	run("POST", url+"&sequence=1", "gzip", compressed("<Table/>"), 200)
	run("POST", url+"&sequence=2", "", strings.NewReader("<Table/>"), 200)
	run("POST", url+"&sequence=2", "", strings.NewReader("conflict"), 409)
	run("POST", url+"&sequence=1", "", strings.NewReader("late"), 409)
	run("POST", url+"&sequence=3", "", nil, 400)
	run("GET", strings.Replace(url, profileTestRoot(job), profileTestRoot(job)+"bad", 1), "", nil, 404)
	// Neither an RCC DataStore token nor a credential for the other engine works.
	run("GET", "/rcc/"+job.token+"/profiles/status?placeId=42", "", nil, 404)

	if studio {
		run("GET", "/rcc/"+rccProfileToken(job.token)+"/profiles/status?placeId=42", "", nil, 404)
	} else {
		run("GET", "/studio/"+job.token+"/profiles/status?placeId=42", "", nil, 404)
	}

	run("GET", strings.Replace(url, "42&", "43&", 1), "", nil, 404)
	run("GET", url+"&ticket=another", "", nil, 400)
	run("POST", url+"&sequence=3", "gzip", strings.NewReader("invalid"), 400)
	run("POST", url+"&sequence=3", "gzip", compressed(strings.Repeat("x", 262_145)), 413)
	run("POST", url+"&sequence=3", "", strings.NewReader(strings.Repeat("x", 262_145)), 413)
	run("POST", "/persistence/profile?placeId=42", "", strings.NewReader("job="+job.token+"&"), 404)
	o.startStore(42, studio)
	run("GET", url, "", nil, 404)

	if calls.Load() != 2 {
		t.Fatal("invalid profile request reached Site")
	}
}

func TestProfileAdapter(t *testing.T) {
	t.Run("Studio", func(t *testing.T) {
		testProfileAdapter(t, true)
	})
	t.Run("RCC", func(t *testing.T) {
		testProfileAdapter(t, false)
	})
}

func testProfileShutdownFlushAndRetry(t *testing.T, studio bool) {
	o := testOrbiter(t)
	j := o.startStore(42, studio)
	mux := o.loopbackMux()
	root := profileTestRoot(j)
	path := root + "/persistence/profile?placeId=42&userId=7&ticket=player&sequence="

	var (
		attempts atomic.Int32
		retired atomic.Bool
	)

	entered := make(chan struct{})
	release := make(chan struct{})
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/persistence/profileLoad":
			io.WriteString(w, "<Table></Table>")
		case "/persistence/profileSave":
			if r.URL.Query().Get("sequence") != "2" || r.URL.Query().Has("final") {
				t.Error("unexpected sequence or leaked control flag")
			}

			if attempts.Add(1) == 1 {
				// A committed write whose response was interrupted must be retried unchanged.
				w.Header().Set("Content-Length", "100")
				io.WriteString(w, "<Table>")

				return
			}

			close(entered)

			select {
			case <-release:
			case <-r.Context().Done():
				return
			}

			io.WriteString(w, "<Table></Table>")
		case "/persistence/close":
			retired.Store(true)
		default:
			t.Error("unexpected path")
		}
	}))

	defer site.Close()

	o.cfg.SiteURL = site.URL

	if w := serveBody(mux, "GET", path+"0", "", ""); w.Code != 200 {
		t.Fatal(w.Code)
	}

	// Saturating DataStore traffic must not prevent profile uploads.
	for len(j.slots) < cap(j.slots) {
		j.slots <- {}
	}

	for len(o.storeSlots) < cap(o.storeSlots) {
		o.storeSlots <- {}
	}

	if w := serveBody(mux, "POST", path+"1", "", "<Table></Table>"); w.Code != 200 {
		t.Fatal(w.Code)
	}

	if attempts.Load() != 0 {
		t.Fatal("unchanged snapshot reached Site")
	}

	done := make(chan struct{})

	go func() {
		o.shutdown()
		close(done)
	}()

	for deadline := time.Now().Add(time.Second); serveBody(mux, "GET", root+"/profiles/status?placeId=42", "", "").Body.String() != "flush"; {
		if time.Now().After(deadline) {
			t.Fatal("missing drain signal")
		}

		time.Sleep(time.Millisecond)
	}

	if w := serveBody(mux, "GET", strings.Replace(path, "ticket=player", "ticket=next", 1)+"0", "", ""); w.Code == 200 {
		t.Error("load while closing")
	}

	result := make(chan int, 1)

	go func() {
		result <- serveBody(mux, "POST", path+"2&final=1", "", "changed").Code
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("save never retried")
	}

	if retired.Load() || j.ctx.Err() != nil {
		t.Error("retired before commit")
	}

	close(release)

	if code := <-result; code != 200 {
		t.Error(code)
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("drain stuck")
	}

	if !retired.Load() || j.ctx.Err() == nil || attempts.Load() != 2 {
		t.Fatal("shutdown did not finish in order")
	}
}

func TestProfileShutdownFlushAndRetry(t *testing.T) {
	t.Run("Studio", func(t *testing.T) {
		testProfileShutdownFlushAndRetry(t, true)
	})
	t.Run("RCC", func(t *testing.T) {
		testProfileShutdownFlushAndRetry(t, false)
	})
}
