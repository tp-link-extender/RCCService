package main

import (
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// writeJoinResult replies to the gameserver with a short plain-text result that it can compare directly
func writeJoinResult(w http.ResponseWriter, allowed bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	if allowed {
		w.Write([]byte("OK"))
		return
	}

	w.Write([]byte("NO"))
}

// validateJoinRoute lets an RCC gameserver ask the Orbiter to check a joining player's ticket with the Site.
// The gameserver reaches it over loopback with its per-job token, and the Orbiter forwards the request with the Orbiter key so no Site credential is exposed to the engine.
func (o *orbiter) validateJoinRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok {
		return
	}
	// Capture the launch before checking the ping token. A replacement
	// starting after authentication cannot lend its launch to this request.
	o.storeMu.Lock()
	job := o.stores[id]
	o.storeMu.Unlock()
	if !o.requirePingToken(w, r, hostPingKey(id)) {
		return
	}
	if job == nil || job.studio || job.ctx.Err() != nil {
		writeJoinResult(w, false)
		return
	}

	query := r.URL.Query()
	values := url.Values{
		"ticket":   {query.Get("ticket")},
		"userId":   {query.Get("userId")},
		"username": {query.Get("username")},
		"placeId":  {strconv.Itoa(id)},
	}

	res, err := o.siteRequest(r.Context(), http.MethodGet, "/api/game/validatejoin?"+values.Encode(), nil, launchHeader, job.launch)
	if err != nil {
		writeJoinResult(w, false)
		return
	}

	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 16))
	allowed := err == nil && res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "OK"

	writeJoinResult(w, allowed)
}
