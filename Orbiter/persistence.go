package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type (
	storeTraffic struct {
		mu sync.Mutex
		reset time.Time
		used int
	}

	// token stays on the host. launch is the generation used by the Site to fence old writes.
	storeJob struct {
		admission studioAdmission
		profiles profileGroup
		stop sync.Once
		token, launch string
		studio bool
		ctx context.Context
		cancel context.CancelFunc
		slots chan struct{}
		storeTraffic
	}
)

const (
	launchHeader = "X-Mercury-Store-Launch"
	maxStoreResponse = 5 << 20
	maxStoreTraffic = 128 << 20
)

func (o *orbiter) retireStore(id int, job *storeJob) {
	o.storeMu.Lock()
	job.cancel()

	if o.stores[id] != job {
		o.storeMu.Unlock()
		return
	}

	delete(o.stores, id)
	o.storeMu.Unlock()

	// Retirement is conditional on this generation. A delayed close cannot retire a replacement.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)

	defer cancel()

	// The Site treats a missing content type as a form submission, even for an empty POST.
	res, err := o.siteRequest(ctx, http.MethodPost, "/persistence/close?placeId="+strconv.Itoa(id), nil, "Content-Type", "application/octet-stream", launchHeader, job.launch)
	if err == nil {
		defer res.Body.Close()
	}

	if err != nil || res.StatusCode != http.StatusOK {
		Log("Could not confirm DataStore retirement for place " + strconv.Itoa(id))
	}
}

func (o *orbiter) startStore(id int, studio bool) *storeJob {
	var secret [32]byte

	rand.Read(secret[:])

	ctx, cancel := context.WithCancel(context.Background())
	job := &storeJob{
		token: hex.EncodeToString(secret[:16]),
		launch: hex.EncodeToString(secret[16:]),
		studio: studio,
		ctx: ctx,
		cancel: cancel,
		slots: make(chan struct{}, 8),
	}

	o.storeMu.Lock()

	defer o.storeMu.Unlock()

	if old := o.stores[id]; old != nil {
		old.cancel()
	}

	job.profiles.init()

	o.stores[id] = job

	return job
}

func (o *orbiter) stopStore(id int, job *storeJob) {
	job.stop.Do(func() {
		job.profiles.drain(job.ctx, id, 6*time.Second)
		o.retireStore(id, job)
	})
}

// RCC normally exits with its pool. Retire its persistence sessions explicitly too.
func (o *orbiter) stopAllStores() {
	var pending sync.WaitGroup

	o.storeMu.Lock()
	for id, job := range o.stores {
		pending.Go(func() {
			o.stopStore(id, job)
		})
	}
	o.storeMu.Unlock()
	pending.Wait()
}

func (o *orbiter) storeFor(id int, studio bool, token string) *storeJob {
	o.storeMu.Lock()

	defer o.storeMu.Unlock()

	job := o.stores[id]
	if job == nil || job.ctx.Err() != nil || job.studio != studio || subtle.ConstantTimeCompare([]byte(token), []byte(job.token)) != 1 {
		return nil
	}

	return job
}

func (o *orbiter) studioFeatures(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.URL.Query().Get("placeId"))
	if err != nil || id < 1 || o.storeFor(id, true, r.PathValue("token")) == nil {
		writeError(w, 404, "not found")
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"HttpAccessAllowed":true,"PersistenceAccessAllowed":true}`)
}

// All workers serving this launch share one Orbiter ingress. Account for wire bytes in both directions.
func (t *storeTraffic) charge(n int) bool {
	t.mu.Lock()

	defer t.mu.Unlock()

	if now := time.Now(); !now.Before(t.reset) {
		t.reset = now.Add(time.Minute)
		t.used = 0
	}

	if n > maxStoreTraffic-t.used {
		t.used = maxStoreTraffic

		return false
	}

	t.used += n

	return true
}

func (o *orbiter) persistenceRoute(w http.ResponseWriter, r *http.Request) {
	controller := http.NewResponseController(w)

	controller.SetReadDeadline(time.Now().Add(o.storeReadTimeout))
	controller.SetWriteDeadline(time.Now().Add(70 * time.Second))

	select {
	case o.storeSlots <- {}:
		defer func() {
			<-o.storeSlots
		}()
	default:
		w.Header().Set("Connection", "close")
		writeError(w, 429, "busy")

		return
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	id, parseErr := strconv.Atoi(q.Get("placeId"))

	if err != nil || parseErr != nil || id < 1 || len(q["placeId"]) != 1 {
		writeError(w, 400, "invalid place")
		return
	}

	op := r.PathValue("operation")
	token := r.PathValue("token")
	studio := token != ""

	if studio {
		if r.Method == http.MethodGet {
			op = "get"
		}

		if op != "get" && op != "set" && op != "increment" {
			writeError(w, 404, "not found")
			return
		}
	} else {
		// RCC's asynchronous HTTP worker drops custom headers.
		var prefix [37]byte
		if _, err := io.ReadFull(r.Body, prefix[:]); err != nil || string(prefix[:4]) != "job=" || prefix[36] != '&' || op != "getV2" && op != "set" && op != "increment" && op != "getSortedValues" {
			writeError(w, 404, "not found")
			return
		}

		token = string(prefix[4:36])
	}

	job := o.storeFor(id, studio, token)
	if job == nil {
		writeError(w, 404, "not found")
		return
	}

	select {
	case job.slots <- {}:
		defer func() {
			<-job.slots
		}()
	default:
		writeError(w, 429, "busy")
		return
	}

	ctx, cancel := context.WithCancel(r.Context())

	defer cancel()

	finished := make(chan struct{})
	stopped := context.AfterFunc(job.ctx, func() {
		cancel()
		controller.SetReadDeadline(time.Now())
		close(finished)
	})

	defer func() {
		if !stopped() {
			<-finished
		}
	}()

	if studio && op == "get" {
		// Legacy Studio prepends the full request URL to background batches.
		keys := q["keys"]
		if len(keys) > 0 && strings.HasPrefix(keys[0], "http://"+loopbackAddr+"/studio/"+token+"/persistence/get?") {
			keys = keys[1:]
		}

		q = {
			"keys": keys,
			"scope": {"universe"},
			"target": {""},
			"type": {"standard"},
		}
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1_600_000))
	if err != nil {
		writeError(w, 413, "invalid body")
		return
	}

	if ctx.Err() != nil || job.ctx.Err() != nil || o.storeFor(id, studio, token) != job {
		writeError(w, 404, "not found")
		return
	}

	if !job.charge(len(body) + len(r.URL.RawQuery)) {
		writeError(w, 429, "budget exceeded")
		return
	}

	q.Set("placeId", strconv.Itoa(id))

	res, err := o.siteRequest(ctx, http.MethodPost, "/persistence/"+op+"?"+q.Encode(), bytes.NewReader(body), "Content-Type", "application/octet-stream", launchHeader, job.launch)
	if err != nil {
		writeError(w, 502, "persistence unavailable")
		return
	}

	defer res.Body.Close()

	if res.ContentLength > maxStoreResponse {
		writeError(w, 502, "invalid response")
		return
	}

	data, err := io.ReadAll(io.LimitReader(res.Body, maxStoreResponse+1))
	if err != nil || len(data) > maxStoreResponse || job.ctx.Err() != nil {
		writeError(w, 502, "invalid response")
		return
	}

	if !job.charge(len(data)) && (op == "get" || op == "getV2" || op == "getSortedValues") {
		writeError(w, 429, "budget exceeded")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.StatusCode)
	w.Write(data)
}
