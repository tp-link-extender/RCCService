package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
)

func hostPingKey(id int) string {
	return fmt.Sprintf("host/%d", id)
}

// dropPingToken forgets key's token, only if it's still token, so a finished job can't report again
func (o *orbiter) dropPingToken(key, token string) {
	o.pingMu.Lock()

	defer o.pingMu.Unlock()

	if o.pingTokens[key] == token {
		delete(o.pingTokens, key)
	}
}

// pingTokenMatches reports whether token is the current one for key, in constant time
func (o *orbiter) pingTokenMatches(key, token string) bool {
	o.pingMu.Lock()

	want, ok := o.pingTokens[key]

	o.pingMu.Unlock()

	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

// requirePingToken refuses a ping without its job's current token. The response is the same as for an unknown route, so the listener doesn't reveal which jobs exist
func (o *orbiter) requirePingToken(w http.ResponseWriter, r *http.Request, key string) bool {
	if o.pingTokenMatches(key, r.PathValue("token")) {
		return true
	}

	writeError(w, http.StatusNotFound, "not found")

	return false
}

// restorePingToken undoes swapPingToken for a run that never started, if token is still current, so a duplicate request can't cut off the run already in progress
func (o *orbiter) restorePingToken(key, token, previous string) {
	o.pingMu.Lock()

	defer o.pingMu.Unlock()

	if o.pingTokens[key] != token {
		return
	}

	if previous == "" {
		delete(o.pingTokens, key)
		return
	}

	o.pingTokens[key] = previous
}

// swapPingToken is issuePingToken that also returns the token it replaced, so a run that fails to start can hand it back with restorePingToken
func (o *orbiter) swapPingToken(key string) (token, previous string, err error) {
	b := make([]byte, 16)

	if _, err := rand.Read(b); err != nil {
		return "", "", fmt.Errorf("generate ping token: %w", err)
	}

	token = hex.EncodeToString(b)

	o.pingMu.Lock()

	defer o.pingMu.Unlock()

	previous = o.pingTokens[key]
	o.pingTokens[key] = token

	return token, previous, nil
}

// pingTokens hold a random token for each job's loopback callback URL. Anything on this machine can reach the loopback listener, including place scripts running inside RCC, so a ping is only accepted with the token of the job's current run, which only that job's script was given

// issuePingToken makes and stores a fresh token for key, replacing any earlier one so a stale job can't report for a newer run
func (o *orbiter) issuePingToken(key string) (string, error) {
	token, _, err := o.swapPingToken(key)

	return token, err
}

func renderPingKey(id string) string {
	return "render/" + id
}
