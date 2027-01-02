package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	c "github.com/TwiN/go-color"
)

// playerCheck holds what the Site last said about a gameserver's admitted players. It lives and dies with its gameserver
type playerCheck struct {
	mu sync.Mutex
	asking bool // a question to the Site is in flight
	remove map[string]bool // the tickets of the players to remove
}

const (
	// maxCheckTickets is the most join tickets one player check may ask about
	maxCheckTickets = 200
	// maxCheckBytes fits a JSON array of maxCheckTickets, with a space after each comma, and any answer about them
	maxCheckBytes = maxCheckTickets*(64+4) + 8
	// playerCheckTimeout bounds each question to the Site, as the next one can't be asked until it ends
	playerCheckTimeout = 10 * time.Second
)

// joinTicketPattern matches a join ticket
var joinTicketPattern = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

// fetchRemovedPlayers asks the Site which of a place's admitted players must be removed, by their join tickets
func (o *orbiter) fetchRemovedPlayers(id int, tickets []string) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), playerCheckTimeout)

	defer cancel()

	question, err := json.Marshal(tickets)
	if err != nil {
		return nil, err
	}

	res, err := o.siteRequest(ctx, http.MethodPost, fmt.Sprintf("/api/game/checkplayers?placeId=%d", id), bytes.NewReader(question), "Content-Type", "application/json")
	if err != nil {
		return nil, err
	}

	body, err := readAndCloseBody(res.Body, maxCheckBytes)
	if err != nil {
		return nil, err
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the Site responded %s", res.Status)
	}

	lines := strings.Split(string(body), "\n")
	if lines[0] != "OK" {
		return nil, errors.New("the Site's answer was not OK")
	}

	remove := make(map[string]bool, len(lines)-1)

	for _, ticket := range lines[1:] {
		remove[ticket] = true
	}

	return remove, nil
}

// parseTickets reads a player check's body, a JSON array of join tickets
func parseTickets(body []byte) ([]string, bool) {
	var tickets []string
	if err := json.Unmarshal(body, &tickets); err != nil || len(tickets) > maxCheckTickets {
		return nil, false
	}

	for _, ticket := range tickets {
		if !joinTicketPattern.MatchString(ticket) {
			return nil, false
		}
	}

	return tickets, true
}

// answer returns which of tickets the Site last said to remove. It never waits for the Site, and reports whether the caller should ask it again
func (c *playerCheck) answer(tickets []string) (remove []string, ask bool) {
	c.mu.Lock()

	defer c.mu.Unlock()

	for _, ticket := range tickets {
		if c.remove[ticket] {
			remove = append(remove, ticket)
		}
	}

	ask = !c.asking
	c.asking = true

	return remove, ask
}

// update records the Site's answer to the question in flight
func (c *playerCheck) update(remove map[string]bool) {
	c.mu.Lock()

	defer c.mu.Unlock()

	c.asking = false
	c.remove = remove
}

// Hosted jobs reconcile locally against their live relay connections. No Site request blocks RCC.
func (o *orbiter) checkPlayersRoute(w http.ResponseWriter, r *http.Request) {
	id, job, ok := o.hostJob(w, r)
	if !ok {
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	body, err := readCallbackBody(w, r, maxCheckBytes)
	tickets, ok := parseTickets(body)

	if err != nil || !ok {
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, "NO")

		return
	}

	var remove []string

	// a server which isn't registered yet has nowhere to keep an answer, and asks again soon
	if server, _ := o.gameserverByID(id); server != nil && server.relay != nil {
		// The relay reconciles every live connection with the Site independently.
		relay := server.relay
		relay.mu.Lock()
		for _, ticket := range tickets {
			p := relay.peers[ticket]
			if p == nil || p.job != job || !p.bound || !p.live() {
				remove = append(remove, ticket)
			}
		}
		relay.mu.Unlock()
	} else if server != nil {
		var ask bool

		remove, ask = server.players.answer(tickets)

		if ask {
			go func() {
				removed, err := o.fetchRemovedPlayers(id, tickets)
				if err != nil {
					Log(c.InYellow(fmt.Sprintf("[players] %d could not check for removed players: %s", id, err.Error())))
				}
				// after a failure there is no answer, so nobody is removed
				server.players.update(removed)
			}()
		}
	}

	io.WriteString(w, strings.Join(append([]string{"OK"}, remove...), "\n"))
}
