package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBuildRenderUpdateRejectsBadCallbacks(t *testing.T) {
	cases := map[string]string{"completed without a body": "Completed", "unknown status": "Exploded"}

	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := buildRenderUpdate([]byte(raw)); !errors.Is(err, errBadCallback) {
				t.Fatalf("err = %v, want errBadCallback", err)
			}
		})
	}
}

func TestBuildRenderUpdateRendering(t *testing.T) {
	got, err := buildRenderUpdate([]byte("Rendering"))
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "Rendering\n" {
		t.Errorf("got %q", got)
	}
}

func TestEncodeRenderUpdateCompletedLayout(t *testing.T) {
	const prefix = "Completed\n"

	body := []byte("bodyimage")
	head := []byte("head")
	got := encodeRenderUpdate("Completed", body, head)

	if !bytes.HasPrefix(got, []byte(prefix)) {
		t.Fatalf("missing status line: %q", got)
	}

	rest := got[len(prefix):]

	if n := binary.BigEndian.Uint32(rest[:4]); n != uint32(len(body)) {
		t.Errorf("body length = %d, want %d", n, len(body))
	}

	if n := binary.BigEndian.Uint32(rest[4:8]); n != uint32(len(head)) {
		t.Errorf("head length = %d, want %d", n, len(head))
	}

	if !bytes.Equal(rest[8:8+len(body)], body) || !bytes.Equal(rest[8+len(body):], head) {
		t.Errorf("images are out of order: %q", rest[8:])
	}
}

func TestEncodeRenderUpdateRendering(t *testing.T) {
	if got := encodeRenderUpdate("Rendering", nil, nil); string(got) != "Rendering\n" {
		t.Errorf("got %q, want the status line alone", got)
	}
}

func TestPlaceRender(t *testing.T) {
	var buf bytes.Buffer

	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1_280, 720))); err != nil {
		t.Fatal(err)
	}

	callback := func(b []byte) []byte {
		return []byte("CompletedPlace\n" + base64.StdEncoding.EncodeToString(b))
	}
	got, err := buildRenderUpdate(callback(buf.Bytes()))

	if err != nil || !bytes.Equal(got, encodeRenderUpdate("Completed", buf.Bytes(), nil)) {
		t.Fatalf("place frame changed or failed: %v", err)
	}

	if _, err := buildRenderUpdate(callback(buf.Bytes()[:50])); !errors.Is(err, errBadCallback) {
		t.Fatal("accepted truncated PNG")
	}

	if got, err := buildRenderUpdate([]byte("Error")); err != nil || string(got) != "Error\n" {
		t.Fatalf("failed render: %q %v", got, err)
	}
}

func TestPostRenderUpdateContract(t *testing.T) {
	var (
		gotPath, gotType, gotAuth string
		gotBody []byte
	)

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotType = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		gotBody = make([]byte, r.ContentLength)

		r.Body.Read(gotBody)
		w.WriteHeader(http.StatusOK)
	}))

	defer site.Close()

	o := newOrbiter({
		Key: "0123456789abcdef-long",
		SiteURL: site.URL,
	}, "v")

	if err := o.postRenderUpdate("render-1", []byte("Rendering\n")); err != nil {
		t.Fatal(err)
	}

	if gotPath != "/api/render/update/render-1" {
		t.Errorf("path = %q", gotPath)
	}

	if gotType != "application/octet-stream" {
		t.Errorf("content type = %q", gotType)
	}

	if gotAuth != "Bearer 0123456789abcdef-long" {
		t.Errorf("authorization = %q", gotAuth)
	}

	if string(gotBody) != "Rendering\n" {
		t.Errorf("body = %q", gotBody)
	}
}

func TestPostRenderUpdateFailsOnNon200(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))

	defer site.Close()

	o := newOrbiter({
		Key: "0123456789abcdef-long",
		SiteURL: site.URL,
	}, "v")

	if err := o.postRenderUpdate("render-1", []byte("Rendering\n")); err == nil {
		t.Fatal("expected an error for a non-200 from the Site")
	}
}

func TestReadPingBodyPlainAndGzipped(t *testing.T) {
	const text = "Rendering"

	plain := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ping/x", strings.NewReader(text))
	got, err := readCallbackBody(plain, req, maxPingBytes)

	if err != nil || string(got) != text {
		t.Fatalf("plain = (%q, %v)", got, err)
	}

	var zipped bytes.Buffer

	zw := gzip.NewWriter(&zipped)

	zw.Write([]byte(text))
	zw.Close()

	req = httptest.NewRequest(http.MethodPost, "/ping/x", &zipped)
	got, err = readCallbackBody(httptest.NewRecorder(), req, maxPingBytes)

	if err != nil || string(got) != text {
		t.Fatalf("gzipped = (%q, %v)", got, err)
	}
}

func TestReadPingBodyRejectsCorruptGzip(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/ping/job1", bytes.NewReader({0x1f, 0x8b, 'x'}))

	if _, err := readCallbackBody(httptest.NewRecorder(), req, maxPingBytes); !errors.Is(err, errBadCallback) {
		t.Errorf("corrupt gzipped ping error = %v, want a bad callback error", err)
	}
}

// a gzip bomb: a few kilobytes that expand past the limit
func TestReadPingBodyStopsGzipBombs(t *testing.T) {
	var zipped bytes.Buffer

	zw := gzip.NewWriter(&zipped)
	zeros := make([]byte, 1<<20)

	for range 65 {
		zw.Write(zeros)
	}

	zw.Close()

	req := httptest.NewRequest(http.MethodPost, "/ping/x", &zipped)

	if _, err := readCallbackBody(httptest.NewRecorder(), req, maxPingBytes); !errors.Is(err, errTooLarge) {
		t.Fatalf("err = %v, want errTooLarge", err)
	}
}

func TestRenderSOAPDoesNotRescanScript(t *testing.T) {
	soap := renderSOAP("job1", "print(_TASK_ID, _RENDER_SCRIPT)")
	if !strings.Contains(soap, "<ns1:id>job1</ns1:id>") {
		t.Errorf("render SOAP does not carry the job id:\n%s", soap)
	}

	// the only copies of either placeholder are the ones that came in with the script
	for _, p := range []string{"_TASK_ID", "_RENDER_SCRIPT"} {
		if n := strings.Count(soap, p); n != 1 {
			t.Errorf("render SOAP holds %d copies of %s, want the script's one only", n, p)
		}
	}
}

func TestRestorePingToken(t *testing.T) {
	o := testOrbiter(t)
	token, previous, _ := o.swapPingToken("k")

	o.restorePingToken("k", token, previous)

	if _, ok := o.pingTokens["k"]; ok {
		t.Errorf("restoring a first token left it behind")
	}

	old, _ := o.issuePingToken("k")
	token, previous, _ = o.swapPingToken("k")
	newer, _ := o.issuePingToken("k")

	// a newer run's token is never rolled back
	o.restorePingToken("k", token, previous)

	if !o.pingTokenMatches("k", newer) {
		t.Errorf("restore rolled back a newer token")
	}

	token, previous, _ = o.swapPingToken("k")

	o.restorePingToken("k", token, previous)

	if !o.pingTokenMatches("k", newer) || o.pingTokenMatches("k", old) {
		t.Errorf("restore did not hand back the previous token")
	}
}

func TestXMLTextEscapes(t *testing.T) {
	const want string = "a &lt; b &amp;&amp; c &gt; d"

	if got := xmlText.Replace("a < b && c > d"); got != want {
		t.Errorf("xmlText = %q, want %q", got, want)
	}
}

func oversizedPNGHeader(width, height int) []byte {
	var buf bytes.Buffer

	buf.Write([]byte("\x89PNG\r\n\x1a\n"))
	buf.Write({0, 0, 0, 13})
	buf.WriteString("IHDR")

	var data [13]byte

	binary.BigEndian.PutUint32(data[:4], uint32(width))
	binary.BigEndian.PutUint32(data[4:8], uint32(height))

	data[8] = 8
	data[9] = 6

	buf.Write(data[:])

	crcInput := append([]byte("IHDR"), data[:]...)

	var checksum [4]byte

	binary.BigEndian.PutUint32(checksum[:], crc32.ChecksumIEEE(crcInput))
	buf.Write(checksum[:])

	return buf.Bytes()
}

func TestBuildRenderUpdateRejectsOversizedSourceImage(t *testing.T) {
	encoded := base64.StdEncoding.EncodeToString(oversizedPNGHeader(maxRenderImagePixels+1, 1))
	_, err := buildRenderUpdate([]byte("Completed\n" + encoded))

	if !errors.Is(err, errBadCallback) {
		t.Fatalf("err = %v, want errBadCallback", err)
	}

	if !strings.Contains(err.Error(), "pixel limit") {
		t.Fatalf("err = %v, want pixel limit rejection before decoding", err)
	}
}

// pngB64 is a small solid PNG, base64 encoded the way RCC sends render images
func pngB64(t *testing.T, w, h int) string {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, w, h))

	for x := range w {
		for y := range h {
			img.Set(x, y, color.RGBA{
				R: uint8(x),
				G: uint8(y),
				B: 128,
				A: 255,
			})
		}
	}

	var buf bytes.Buffer

	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func TestAvatarScenePreservesLegacyImages(t *testing.T) {
	raw := "Completed\n" + pngB64(t, 16, 16) + "\n" + pngB64(t, 16, 16)
	legacy, err := buildRenderUpdate([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	scene := "{\n\t\"files\": {}\n}"
	got, err := buildRenderUpdate([]byte(raw + "\n" + scene))
	if err != nil || !bytes.Equal(got, append(legacy, scene...)) {
		t.Fatalf("avatar update lost image or scene: %v", err)
	}
}

func TestBuildRenderUpdateCompletedScalesImages(t *testing.T) {
	const prefix = "Completed\n"

	raw := []byte("Completed\n" + pngB64(t, 16, 16) + "\n" + pngB64(t, 16, 16))

	got, err := buildRenderUpdate(raw)
	if err != nil {
		t.Fatalf("completed render rejected: %v", err)
	}

	rest := got[len(prefix):]
	bodyLen := binary.BigEndian.Uint32(rest[:4])
	headLen := binary.BigEndian.Uint32(rest[4:8])

	if bodyLen == 0 || headLen == 0 {
		t.Fatalf("lengths = (%d, %d), want both images present", bodyLen, headLen)
	}

	images := rest[8:]
	if uint32(len(images)) != bodyLen+headLen {
		t.Fatalf("image bytes = %d, want %d", len(images), bodyLen+headLen)
	}

	for _, img := range [][]byte{images[:bodyLen], images[bodyLen:]} {
		decoded, err := png.Decode(bytes.NewReader(img))
		if err != nil {
			t.Fatalf("image is not a PNG: %v", err)
		}

		_ = decoded
	}
}

func TestBuildRenderUpdateCompletedWithoutHead(t *testing.T) {
	got, err := buildRenderUpdate([]byte("Completed\n" + pngB64(t, 8, 8)))
	if err != nil {
		t.Fatal(err)
	}

	if headLen := binary.BigEndian.Uint32(got[len("Completed\n")+4:]); headLen != 0 {
		t.Errorf("head length = %d, want 0 when the callback has no head", headLen)
	}
}

// serveBody sends a request with a body through a handler and returns the recorder
func serveBody(h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))

	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, req)

	return rec
}

func TestDuplicateRenderKeepsTheFirstRunsToken(t *testing.T) {
	const script string = `print("http://127.0.0.1:64990/ping/job1")`

	pool, _ := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		w.Write([]byte("ok"))
	})
	o := testOrbiter(t)
	o.pool = pool

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/job1", testKey, script); rec.Code != http.StatusAccepted {
		t.Fatalf("first render = %d, want 202", rec.Code)
	}

	o.pingMu.Lock()

	first := o.pingTokens[renderPingKey("job1")]

	o.pingMu.Unlock()

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/job1", testKey, script); rec.Code != http.StatusInternalServerError {
		t.Fatalf("duplicate render = %d, want 500", rec.Code)
	}

	if !o.pingTokenMatches(renderPingKey("job1"), first) {
		t.Errorf("a refused duplicate render replaced the running render's ping token")
	}
}

// render scripts upload their result up to 3 times, so a failed report to the Site must leave the token usable
func TestRenderCompletedCanBeRetriedAfterTheSiteFails(t *testing.T) {
	var siteCalls atomic.Int32

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if siteCalls.Add(1) == 1 {
			http.Error(w, "restarting", http.StatusBadGateway)
		}
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL
	token, _ := o.issuePingToken(renderPingKey("job1"))
	body := "Completed\n" + pngB64(t, 8, 8)

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/ping/job1/"+token, "", body); rec.Code != http.StatusInternalServerError {
		t.Errorf("ping while the Site is down = %d, want 500", rec.Code)
	}

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/ping/job1/"+token, "", body); rec.Code != http.StatusOK {
		t.Errorf("retried ping = %d, want 200", rec.Code)
	}

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/ping/job1/"+token, "", body); rec.Code != http.StatusNotFound {
		t.Errorf("ping after the result was reported = %d, want 404", rec.Code)
	}
}

// RCC answers BatchJobEx only once the render script has finished, so the Completed ping always arrives while the submit is still waiting
func TestRenderCompletedDuringSubmitIsAccepted(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))

	defer site.Close()

	var closes, pingCode atomic.Int32

	o := testOrbiter(t)
	pngBody := pngB64(t, 8, 8)
	pool, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		if call.action == "http://roblox.com/CloseJob" {
			closes.Add(1)
			return
		}

		_, rest, _ := strings.Cut(call.body, "/ping/job1/")
		token, _, _ := strings.Cut(rest, `"`)

		pingCode.Store(int32(serveBody(o.loopbackMux(), http.MethodPost, "/ping/job1/"+token, "", "Completed\n"+pngBody).Code))
		w.Write([]byte("ok"))
	})
	o.pool = pool
	o.cfg.SiteURL = site.URL

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/job1", testKey, `print("http://127.0.0.1:64990/ping/job1")`); rec.Code != http.StatusAccepted {
		t.Errorf("POST /render/job1 = %d, want 202; body: %s", rec.Code, rec.Body.String())
	}

	if code := pingCode.Load(); code != http.StatusOK {
		t.Errorf("Completed ping = %d, want 200", code)
	}

	if n := closes.Load(); n != 0 {
		t.Errorf("a finished render was closed %d times", n)
	}

	if pool.getJob("render", "job1") != nil || len(inst.jobs) != 0 {
		t.Errorf("the finished render kept its slot")
	}
}

func TestRenderPingRouteReportsToSiteAndKeepsSlotWhileRendering(t *testing.T) {
	var (
		mu sync.Mutex
		gotPath, gotAuth string
		gotBody []byte
		siteCalls atomic.Int32
	)

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteCalls.Add(1)

		body, _ := io.ReadAll(r.Body)

		mu.Lock()

		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), body

		mu.Unlock()
	}))

	defer site.Close()

	pool, inst := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		w.Write([]byte("ok"))
	})
	o := testOrbiter(t)
	o.pool = pool
	o.cfg.SiteURL = site.URL
	j := addTestJob(pool, inst, "render", "job1")
	token1, _ := o.issuePingToken(renderPingKey("job1"))

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/ping/job1/"+token1, "", "Rendering"); rec.Code != http.StatusOK {
		t.Fatalf("POST /ping/job1 = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}

	mu.Lock()

	defer mu.Unlock()

	if gotPath != "/api/render/update/job1" {
		t.Errorf("site path = %q, want the render update route", gotPath)
	}

	if gotAuth != "Bearer "+testKey {
		t.Errorf("site Authorization = %q, want the orbiter key", gotAuth)
	}

	if string(gotBody) != "Rendering\n" {
		t.Errorf("site body = %q, want the Rendering update", gotBody)
	}

	// the render is still in progress, so it keeps its slot until it completes
	if pool.getJob("render", "job1") != j {
		t.Errorf("a Rendering ping freed the render slot")
	}
	// a bad callback is refused before the Site is told
	addTestJob(pool, inst, "render", "job2")

	token2, _ := o.issuePingToken(renderPingKey("job2"))

	if rec := serveBody(o.loopbackMux(), http.MethodPost, "/ping/job2/"+token2, "", "Exploded"); rec.Code != http.StatusBadRequest {
		t.Errorf("bad callback ping = %d, want 400", rec.Code)
	}

	if n := siteCalls.Load(); n != 1 {
		t.Errorf("site calls after a bad callback = %d, want the one good report", n)
	}
}

func TestRenderStartRouteRejectsBadIDAndOversizedScript(t *testing.T) {
	var calls atomic.Int32

	pool, _ := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		calls.Add(1)
		w.Write([]byte("ok"))
	})
	o := testOrbiter(t)
	o.pool = pool

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/bad.id", testKey, "print(1)"); rec.Code != http.StatusBadRequest {
		t.Errorf("POST with a dotted id = %d, want 400", rec.Code)
	}

	big := strings.Repeat("x", maxScriptBytes+1)

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/job1", testKey, big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("POST with an oversized script = %d, want 413", rec.Code)
	}

	if n := calls.Load(); n != 0 {
		t.Errorf("rejected renders still reached RCC %d times", n)
	}
}

func TestRenderStartRouteSubmitsToRCC(t *testing.T) {
	var (
		mu sync.Mutex
		calls []soapCall
	)

	pool, _ := testPoolWithRCC(t, func(w http.ResponseWriter, call soapCall) {
		mu.Lock()

		calls = append(calls, call)

		mu.Unlock()
		w.Write([]byte("ok"))
	})
	o := testOrbiter(t)
	o.pool = pool

	if rec := serveBody(o.privateMux(), http.MethodPost, "/render/job1", testKey, `print("hi", "http://127.0.0.1:64990/ping/job1")`); rec.Code != http.StatusAccepted {
		t.Fatalf("POST /render/job1 = %d, want 202; body: %s", rec.Code, rec.Body.String())
	}

	mu.Lock()

	defer mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("fake RCC got %d requests, want the one render submit", len(calls))
	}

	if !strings.Contains(calls[0].body, "<ns1:id>job1</ns1:id>") {
		t.Errorf("render SOAP does not carry the job id:\n%s", calls[0].body)
	}

	if !strings.Contains(calls[0].body, xmlText.Replace(`print("hi", "http://127.0.0.1:64990/ping/job1/`)) {
		t.Errorf("render SOAP does not carry the script:\n%s", calls[0].body)
	}

	if pool.getJob("render", "job1") == nil {
		t.Errorf("the render job was not registered with the pool")
	}
}
