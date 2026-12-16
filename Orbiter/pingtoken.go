package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
)

// pingTokens hold a random token for each job's loopback callback URL. Anything on this machine can reach the loopback listener, including place scripts running inside RCC, so a ping is only accepted with the token of the job's current run, which only that job's script was given

// issuePingToken makes and stores a fresh token for key, replacing any earlier one so a stale job can't report for a newer run
func (o *orbiter) issuePingToken(key string) (string, error) {
	b := make([]byte, 16)

	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate ping token: %w", err)
	}

	token := hex.EncodeToString(b)

	o.pingMu.Lock()
	o.pingTokens[key] = token
	o.pingMu.Unlock()

	return token, nil
}

// pingTokenMatches reports whether token is the current one for key, in constant time
func (o *orbiter) pingTokenMatches(key, token string) bool {
	o.pingMu.Lock()
	want, ok := o.pingTokens[key]
	o.pingMu.Unlock()

	return ok && subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

// dropPingToken forgets key's token, only if it's still token, so a finished job can't report again
func (o *orbiter) dropPingToken(key, token string) {
	o.pingMu.Lock()

	defer o.pingMu.Unlock()

	if o.pingTokens[key] == token {
		delete(o.pingTokens, key)
	}
}

func hostPingKey(id int) string {
	return fmt.Sprintf("host/%d", id)
}

func renderPingKey(id string) string {
	return "render/" + id
}

// requirePingToken refuses a ping without its job's current token. The response is the same as for an unknown route, so the listener doesn't reveal which jobs exist
func (o *orbiter) requirePingToken(w http.ResponseWriter, r *http.Request, key string) bool {
	if o.pingTokenMatches(key, r.PathValue("token")) {
		return true
	}

	writeError(w, http.StatusNotFound, "not found")

	return false
}
