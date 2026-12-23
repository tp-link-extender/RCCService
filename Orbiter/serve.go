package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	c "github.com/TwiN/go-color"
)

// serveScript is a place's serve loadscript from the Site, handed to one Studio process
type serveScript struct {
	token string
	body []byte
}

var (
	reBaseURL = regexp.MustCompile(`local url = "https://" \.\. "([^"]+)"`) // the serve loadscript sets this up with the Site's Domain
	rePresenceURL = regexp.MustCompile(`[a-z]+://[^"'\s]+/game/serverpresence\?ticket=[^"'\s]+`)
	hostnamePattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// hostpingURL is where RCC scripts send a hosted place's statuses, with the run's ping token
func hostpingURL(id int, token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/hostping/%d/%s", loopbackPort, id, token)
}

// isSafeHostPort reports whether s is a plain hostname or IP literal, with an optional numeric port, safe to insert into Lua
func isSafeHostPort(s string) bool {
	host := s

	if strings.Contains(s, ":") {
		var (
			portStr string
			err error
		)

		host, portStr, err = net.SplitHostPort(s)
		if err != nil {
			return false
		}

		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return false
		}
	}

	if net.ParseIP(host) != nil {
		return true
	}

	return hostnamePattern.MatchString(host)
}

// luaQuote returns s as a Lua 5.1 double-quoted string literal, escaping backslashes, quotes and control bytes with Lua's own escapes and leaving UTF-8 bytes as they are, unlike strconv.Quote's Go-only \u and \x escapes
func luaQuote(s string) string {
	var b strings.Builder

	b.Grow(len(s) + 2)
	b.WriteByte('"')

	for i := range len(s) {
		switch c := s[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\a':
			b.WriteString(`\a`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\v':
			b.WriteString(`\v`)
		default:
			if c < 0x20 || c == 0x7f {
				fmt.Fprintf(&b, `\%03d`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}

	b.WriteByte('"')

	return b.String()
}

// fetchServeScript gets a place's serve loadscript from the Site, which only gives it out with the key
func (o *orbiter) fetchServeScript(id int) ([]byte, error) {
	url := fmt.Sprintf("%s/game/%d/serve", o.cfg.SiteURL, id)

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build serve request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+o.cfg.Key)

	res, err := o.site.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch serve script: %w", err)
	}

	defer res.Body.Close()

	body, err := io.ReadAll(io.LimitReader(res.Body, maxScriptBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read serve script: %w", err)
	}

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch serve script: status %d: %s", res.StatusCode, string(body))
	}

	if len(body) > maxScriptBytes {
		return nil, fmt.Errorf("serve script exceeds %d MiB", maxScriptBytes>>20)
	}

	return body, nil
}

// registerServeScript stores a serve script under a fresh token and returns the token
func (o *orbiter) registerServeScript(id int, body []byte) (string, error) {
	b := make([]byte, 16)

	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate serve token: %w", err)
	}

	token := hex.EncodeToString(b)

	o.serveMu.Lock()

	o.serves[id] = serveScript{
		token: token,
		body: body,
	}

	o.serveMu.Unlock()

	return token, nil
}

// removeServeScript forgets a place's serve script, only if it's still the one with token
func (o *orbiter) removeServeScript(id int, token string) {
	if token == "" {
		return
	}

	o.serveMu.Lock()

	defer o.serveMu.Unlock()

	if cur, ok := o.serves[id]; ok && cur.token == token {
		delete(o.serves, id)
	}
}

// serveRoute serves a Studio process its serve script, to a request that carries the token
func (o *orbiter) serveRoute(w http.ResponseWriter, r *http.Request) {
	id, ok := gameserverID(w, r)
	if !ok {
		return
	}

	o.serveMu.RLock()

	s, found := o.serves[id]

	o.serveMu.RUnlock()

	if !found || subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("t")), []byte(s.token)) != 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Write(s.body)
}

// validateJoinURL is where an RCC host script asks the Orbiter to check a joining player's ticket, with the run's ping token
func validateJoinURL(id int, token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/validatejoin/%d/%s", loopbackPort, id, token)
}

// hostScriptFor fills the host script's placeholders from the config and a serve loadscript
func hostScriptFor(cfg config, serve string, id int, pingToken string) string {
	baseURL := cfg.Domain

	if m := reBaseURL.FindStringSubmatch(serve); m != nil && isSafeHostPort(m[1]) {
		baseURL = m[1]
	}

	// RCC's own hosting script loads places via the asset route, not the rbxclient /game/{id} route that Studio-based hosting uses
	mapLocation := fmt.Sprintf("https://%s/asset/?id=%d", baseURL, id)

	var (
		// matches the serverpresence URL directly instead of assuming how the loadscript spells out its Visit:SetPing call
		presenceLine string
		serverTicket string
	)

	if presenceURL := rePresenceURL.FindString(serve); presenceURL != "" {
		presenceLine = fmt.Sprintf("pcall(function() Visit:SetPing(%s, 30) end)", luaQuote(presenceURL))

		if parsed, err := url.Parse(presenceURL); err == nil {
			serverTicket = parsed.Query().Get("ticket")
		}
	}

	// the Site only gives a place file to the server it issued the place's current ticket to
	if serverTicket != "" {
		mapLocation += "&serverTicket=" + url.QueryEscape(serverTicket)
	}

	switch {
	case cfg.MapOverride && cfg.MapLocation == "none": // "none" skips map loading (tests)
		mapLocation = ""
	case cfg.MapOverride:
		mapLocation = cfg.MapLocation
	}

	// a single-pass replacer, so a substituted value is never rescanned for placeholders
	replacer := strings.NewReplacer("_BASE_URL", baseURL, "_PLACE_ID", strconv.Itoa(id), "_MAP_LOCATION", luaQuote(mapLocation), "_SERVER_PORT", strconv.Itoa(idToPort(id)), "_PRESENCE_PING", presenceLine, "_HOSTPING_URL", hostpingURL(id, pingToken), "_VALIDATE_JOIN_URL", validateJoinURL(id, pingToken), "_SERVER_TICKET", luaQuote(serverTicket))

	return replacer.Replace(rccHostScript)
}

// composeHostScript builds the inline, RCC-safe host script for a place. Most of its parameters come from the Site's serve loadscript, which already has the right domain, map and authentication
func (o *orbiter) composeHostScript(id int, pingToken string) (string, error) {
	serve, err := o.fetchServeScript(id)
	if err != nil {
		return "", err
	}

	script := hostScriptFor(o.cfg, string(serve), id, pingToken)

	Log(c.InBlue(fmt.Sprintf("[compose] %d - host script ready (%d chars)", id, len(script))))

	return script, nil
}
