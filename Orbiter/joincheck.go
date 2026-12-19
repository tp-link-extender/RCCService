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
	if !ok || !o.requirePingToken(w, r, hostPingKey(id)) {
		return
	}

	query := r.URL.Query()
	values := url.Values{
		"ticket": {query.Get("ticket")},
		"userId": {query.Get("userId")},
		"username": {query.Get("username")},
		"placeId": {strconv.Itoa(id)},
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, o.cfg.SiteURL+"/api/game/validatejoin?"+values.Encode(), nil)
	if err != nil {
		writeJoinResult(w, false)
		return
	}

	req.Header.Set("Authorization", "Bearer "+o.cfg.Key)

	res, err := o.site.Do(req)
	if err != nil {
		writeJoinResult(w, false)
		return
	}

	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, 16))
	allowed := err == nil && res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "OK"

	writeJoinResult(w, allowed)
}
