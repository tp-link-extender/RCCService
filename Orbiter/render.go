package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
	"github.com/kovidgoyal/imaging"
)

const (
	// render pings carry base64 images, so they're far bigger than scripts
	maxPingBytes = 64 << 20
	maxScriptBytes = 8 << 20
	// source images are resized before forwarding; cap decoded pixels to bound memory use
	maxRenderImagePixels = 16 * 1_024 * 1_024
	// the sizes the Site's render images are scaled to
	bodyResolution = 420
	headResolution = 150
)

var (
	// xmlText escapes text going into the SOAP templates, so a < or & in a script or ID can't break (or add to) the envelope
	xmlText = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	// errTooLarge marks a body over its size limit (413)
	errTooLarge = errors.New("request body too large")
	// errBadCallback marks a callback body that can't be used (400)
	errBadCallback = errors.New("bad callback body")
)

// compressImage decodes a base64 image and scales it to a PNG, resolution pixels square
func compressImage(b64 string, resolution int, compressed *bytes.Buffer) error {
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return fmt.Errorf("failed to decode base64 of image: %w", err)
	}

	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to read image dimensions: %w", err)
	}

	if config.Width <= 0 || config.Height <= 0 || config.Width > maxRenderImagePixels/config.Height {
		return fmt.Errorf("image dimensions exceed the %d pixel limit", maxRenderImagePixels)
	}

	srcimg, err := imaging.Decode(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("failed to decode image from data: %w", err)
	}

	// Lanczos my beloved 💖 (change it to something faster idc)
	img := imaging.Resize(srcimg, resolution, resolution, imaging.Lanczos)
	if img == nil {
		return errors.New("failed to create image from data")
	}

	return imaging.Encode(compressed, img, imaging.PNG)
}

// compressRenderImages scales a render's body image, and its head image when there is one
func compressRenderImages(bodyB64 string, headB64 *string) (body, head []byte, err error) {
	var (
		wg sync.WaitGroup
		bodyBuf, headBuf bytes.Buffer
		bodyErr, headErr error
	)
	// the two are compressed concurrently into their own buffers, so their order can't mix
	wg.Go(func() {
		bodyErr = compressImage(bodyB64, bodyResolution, &bodyBuf)
	})

	if headB64 != nil {
		wg.Go(func() {
			headErr = compressImage(*headB64, headResolution, &headBuf)
		})
	}

	wg.Wait()

	if bodyErr != nil {
		return nil, nil, fmt.Errorf("compress body image: %w", bodyErr)
	}

	if headErr != nil {
		return nil, nil, fmt.Errorf("compress head image: %w", headErr)
	}

	return bodyBuf.Bytes(), headBuf.Bytes(), nil
}

// encodeRenderUpdate builds the body the Site expects: the status line, then for Completed the big-endian body and head lengths followed by the images
func encodeRenderUpdate(status string, body, head []byte) []byte {
	var buf bytes.Buffer

	buf.WriteString(status)
	buf.WriteByte('\n')

	if status == "Completed" {
		binary.Write(&buf, binary.BigEndian, uint32(len(body)))
		binary.Write(&buf, binary.BigEndian, uint32(len(head)))
		buf.Write(body)
		buf.Write(head)
	}

	return buf.Bytes()
}

// buildRenderUpdate turns RCC's render callback into the Site's update body
func buildRenderUpdate(raw []byte) ([]byte, error) {
	data := strings.SplitN(string(raw), "\n", 4)
	status := data[0]

	switch status {
	case "Error", "Rendering":
		return encodeRenderUpdate(status, nil, nil), nil
	case "CompletedPlace":
		// RCC already rendered at the target resolution. Keep the whole camera frame.
		if len(data) != 2 {
			return nil, fmt.Errorf("%w: expected one place image", errBadCallback)
		}

		body, err := base64.StdEncoding.DecodeString(data[1])
		if err != nil {
			return nil, fmt.Errorf("%w: invalid place image encoding", errBadCallback)
		}

		cfg, err := png.DecodeConfig(bytes.NewReader(body))
		if err != nil || cfg.Width != 1_280 || cfg.Height != 720 {
			return nil, fmt.Errorf("%w: expected a 1280x720 PNG", errBadCallback)
		}

		if _, err := png.Decode(bytes.NewReader(body)); err != nil {
			return nil, fmt.Errorf("%w: incomplete place image", errBadCallback)
		}

		return encodeRenderUpdate("Completed", body, nil), nil
	case "Completed":
		if len(data) < 2 {
			return nil, fmt.Errorf("%w: completed without a body image", errBadCallback)
		}

		var headB64 *string

		if len(data) >= 3 {
			headB64 = &data[2]
		}

		body, head, err := compressRenderImages(data[1], headB64)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errBadCallback, err)
		}

		update := encodeRenderUpdate(status, body, head)
		// The optional avatar scene follows the length-delimited PNGs. Older Sites ignore it.
		if len(data) == 4 && len(data[3]) <= 12<<20 && strings.HasPrefix(data[3], "{") {
			update = append(update, data[3]...)
		}

		return update, nil
	}

	return nil, fmt.Errorf("%w: unknown render status %q", errBadCallback, status)
}

// postRenderUpdate reports a render's progress to the Site's render update route
func (o *orbiter) postRenderUpdate(id string, payload []byte) error {
	res, err := o.siteRequest(context.Background(), http.MethodPost, "/api/render/update/"+id, bytes.NewReader(payload), "Content-Type", "application/octet-stream")
	if err != nil {
		return err
	}

	defer res.Body.Close()

	io.Copy(io.Discard, res.Body)

	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the Site responded %s", res.Status)
	}

	return nil
}

// readCallbackBody reads a body RCC sent of at most limit bytes, gunzipping it when it's gzipped, as RCC does to bigger ones
func readCallbackBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	readBody, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, errTooLarge
		}

		return nil, fmt.Errorf("read request body: %w", err)
	}

	// if the body is gzipped, unzip it
	if !bytes.HasPrefix(readBody, []byte("\x1f\x8b")) {
		return readBody, nil
	}

	reader, err := gzip.NewReader(bytes.NewReader(readBody))
	if err != nil {
		return nil, fmt.Errorf("%w: create gzip reader: %w", errBadCallback, err)
	}

	// limited after unzipping too, so a small gzip bomb can't expand without bound
	readBody, err = io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read gzipped body: %w", errBadCallback, err)
	}

	if int64(len(readBody)) > limit {
		return nil, errTooLarge
	}

	return readBody, nil
}

// renderPingRoute takes RCC's render callback on the loopback listener and passes it to the Site
func (o *orbiter) renderPingRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := renderID(w, r)
	if !ok || !o.requirePingToken(w, r, renderPingKey(id)) {
		return
	}

	raw, err := readCallbackBody(w, r, maxPingBytes)
	if errors.Is(err, errTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}

	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	payload, err := buildRenderUpdate(raw)
	if errors.Is(err, errBadCallback) {
		Log(c.InRed("Render " + id + " sent a bad callback: " + err.Error()))
		writeError(w, http.StatusBadRequest, err.Error())

		return
	}

	if err != nil {
		Log(c.InRed("Render " + id + ": " + err.Error()))
		writeError(w, http.StatusInternalServerError, err.Error())

		return
	}

	if err := o.postRenderUpdate(id, payload); err != nil {
		Log(c.InRed("Failed to send render " + id + " to the Site: " + err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to report render to the Site: "+err.Error())

		return
	}

	// a render keeps its slot and its token while it's still in progress, or while its result hasn't reached the Site, as the script retries a failed upload. Drop the token first, so a submit that notices the freed slot can't restore it
	if !bytes.HasPrefix(payload, []byte("Rendering\n")) {
		o.dropPingToken(renderPingKey(id), r.PathValue("token"))
		o.pool.freeRenderSlot(id)
	}

	Log(c.InGreen("Render " + id + " reported to the Site"))
	w.WriteHeader(http.StatusOK)
}

// renderPingURL is the loopback callback the Site writes into render scripts, without a token
func renderPingURL(id string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/ping/%s", loopbackPort, id)
}

// renderSOAP is the BatchJobEx request for a render. The single-pass replacer fills every placeholder at once, so placeholder-like text inside the script is never rewritten.
func renderSOAP(id, script string) string {
	return strings.NewReplacer("_TASK_ID", xmlText.Replace(id), "_RENDER_SCRIPT", xmlText.Replace(script)).Replace(renderTemplate)
}

// withRenderPingToken adds token to the render script's callback URL. The Site writes the URL as a double-quoted Lua string, and its escaping leaves every character of the URL as written, so it appears literally. A script without the URL could never report back, so it's refused
func withRenderPingToken(script, id, token string) (string, bool) {
	// matched with its closing quote, so /ping/1 doesn't also match /ping/12
	quoted := renderPingURL(id) + `"`
	if !strings.Contains(script, quoted) {
		return "", false
	}

	return strings.ReplaceAll(script, quoted, renderPingURL(id)+"/"+token+`"`), true
}

// renderStartRoute starts a render from the Site. The body is the render loadscript, already carrying its PING_URL (the loopback callback)
func (o *orbiter) renderStartRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := renderID(w, r)
	if !ok {
		return
	}

	Log(c.InBlue("Received render request for " + id))

	script, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxScriptBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeError(w, http.StatusRequestEntityTooLarge, "render script is larger than 8 MiB")
			return
		}

		writeError(w, http.StatusBadRequest, "failed to read render script: "+err.Error())

		return
	}

	pingKey := renderPingKey(id)

	pingToken, previous, err := o.swapPingToken(pingKey)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	tokened, ok := withRenderPingToken(string(script), id, pingToken)
	if !ok {
		o.restorePingToken(pingKey, pingToken, previous)
		writeError(w, http.StatusBadRequest, "render script doesn't call back to "+renderPingURL(id))

		return
	}

	if err := o.pool.Submit(id, "render", renderSOAP(id, tokened)); err != nil {
		o.restorePingToken(pingKey, pingToken, previous)
		Log(c.InRed("Failed to start render " + id + ": " + err.Error()))
		writeError(w, http.StatusInternalServerError, "failed to start render: "+err.Error())

		return
	}
	// a render that never calls back loses its slot after renderSlotTimeout, and its token with it
	time.AfterFunc(renderSlotTimeout, func() {
		o.dropPingToken(pingKey, pingToken)
	})
	w.WriteHeader(http.StatusAccepted)
}
