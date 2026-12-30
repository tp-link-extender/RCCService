package main

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Retry a previous failed close only under an exclusive start or drain claim for this place.
func (p *pool) confirmHostStopped(ctx context.Context, id int, retry bool) error {
	jobID := strconv.Itoa(id)
	p.mu.Lock()
	unconfirmed := p.unconfirmed[jobID]
	active := p.jobs[jobKey("host", jobID)] != nil
	p.mu.Unlock()

	if active || (unconfirmed != nil && !retry) {
		return errors.New("RCC job shutdown was not acknowledged")
	}
	if unconfirmed != nil {
		return p.closeJobOn(ctx, unconfirmed, jobID)
	}
	return ctx.Err()
}

// The caller holds the Site's launch reservation until the purge transaction commits.
// This extra guard covers starts already inside the Orbiter, including those with a host script.
func (o *orbiter) drain(ctx context.Context, id int) error {
	o.gsMu.Lock()
	if o.stopping || o.draining[id] {
		o.gsMu.Unlock()
		return errors.New("shutdown already in progress")
	}
	o.draining[id] = true
	start := o.starting[id]
	server := o.servers[id]
	if start != nil {
		start.closing = true
	}
	o.gsMu.Unlock()

	defer func() {
		o.gsMu.Lock()
		delete(o.draining, id)
		o.gsMu.Unlock()
	}()

	if start != nil {
		// A cancelled start only signals done after its engine has been torn down.
		select {
		case <-start.done:
		case <-ctx.Done():
			return ctx.Err()
		}
		server, _ = o.gameserverByID(id)
	}

	if server != nil {
		go server.stop()
		select {
		case <-server.done:
			if server.stopErr != nil {
				return server.stopErr
			}
		case <-ctx.Done():
			return ctx.Err()
		}
		// In particular, Studio's Kill can return before the process exits.
		select {
		case <-server.gone:
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	return o.pool.confirmHostStopped(ctx, id, start == nil && server == nil)
}

// A separate route makes older Orbiters fail closed instead of acknowledging a best-effort close.
func (o *orbiter) drainRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	if err := o.drain(ctx, id); err != nil {
		writeError(w, http.StatusConflict, "could not confirm server shutdown: "+err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
