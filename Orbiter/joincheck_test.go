package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateJoinRouteForwardsToSite(t *testing.T) {
	var gotAuth, gotTicket, gotUserID, gotUsername, gotPlaceID, gotLaunch string

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/game/validatejoin" {
			http.NotFound(w, r)
			return
		}

		gotAuth = r.Header.Get("Authorization")
		gotLaunch = r.Header.Get(launchHeader)
		gotTicket = r.URL.Query().Get("ticket")
		gotUserID = r.URL.Query().Get("userId")
		gotUsername = r.URL.Query().Get("username")
		gotPlaceID = r.URL.Query().Get("placeId")

		if r.URL.Query().Get("userId") == "42" {
			w.Write([]byte("OK"))
			return
		}

		http.Error(w, "NO", http.StatusForbidden)
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL
	job := o.startStore(7, false)

	token, err := o.issuePingToken(hostPingKey(7))
	if err != nil {
		t.Fatal(err)
	}

	mux := o.loopbackMux()
	rec := serveBody(mux, http.MethodPost, "/validatejoin/7/"+token+"?ticket=abc123&userId=42&username=Alice+Bob", "", "")

	if rec.Code != http.StatusOK || rec.Body.String() != "OK" {
		t.Fatalf("allowed validatejoin = %d %q, want 200 OK", rec.Code, rec.Body.String())
	}

	if gotLaunch != job.launch || gotAuth != "Bearer "+testKey || gotTicket != "abc123" || gotUserID != "42" || gotUsername != "Alice Bob" || gotPlaceID != "7" {
		t.Errorf("forwarded request = (%q, %q, %q, %q, %q)", gotAuth, gotTicket, gotUserID, gotUsername, gotPlaceID)
	}

	rec = serveBody(mux, http.MethodPost, "/validatejoin/7/"+token+"?ticket=abc123&userId=99&username=Alice", "", "")

	if rec.Code != http.StatusOK || rec.Body.String() != "NO" {
		t.Fatalf("denied validatejoin = %d %q, want 200 NO", rec.Code, rec.Body.String())
	}

	for _, path := range []string{
		"/validatejoin/7/wrong?ticket=abc123&userId=42&username=Alice",
		"/validatejoin/8/" + token + "?ticket=abc123&userId=42&username=Alice",
	} {
		rec = serveBody(mux, http.MethodPost, path, "", "")

		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s = %d, want 404", path, rec.Code)
		}
	}
}
