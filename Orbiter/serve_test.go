package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serveLoadscript is the part of the Site's serve loadscript the host script reads
const serveLoadscript = `local url = "https://" .. "mercs.dev"
Visit:SetPing("https://mercs.dev/game/serverpresence?ticket=abc123", 30)`

// placeholders every host script must have filled in
var hostPlaceholders = []string{
	"_BASE_URL",
	"_PLACE_ID",
	"_MAP_LOCATION",
	"_SERVER_PORT",
	"_PRESENCE_PING",
	"_HOSTPING_URL",
	"_SERVER_TICKET",
	"_PERSISTENCE_TOKEN",
	"_PROFILE_ROOT",
	"_PROFILE_MARKER",
	"_VALIDATE_JOIN_URL",
	"_CHECK_PLAYERS_URL",
}

func TestComposeHostScriptFailsWhenTheSiteDoes(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusInternalServerError)
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL

	if _, err := o.composeHostScript(42, "tok", {
		token: "store",
		launch: "launch",
	}); err == nil || !strings.Contains(err.Error(), "fetch serve script") {
		t.Errorf("composeHostScript error = %v, want a fetch serve script error", err)
	}
}

func TestComposeHostScriptFetchesAndFills(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/game/42/serve" {
			http.NotFound(w, r)
			return
		}

		w.Write([]byte(serveLoadscript))
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL

	script, err := o.composeHostScript(42, "tok", {
		token: "store",
		launch: "launch",
	})
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(script, `game:Load("https://mercs.dev/asset/?id=42&serverTicket=abc123")`) {
		t.Errorf("composed script does not load the serve script's map")
	}

	start := strings.Index(script, "NetworkServer:Start(")

	for _, fragment := range []string{
		`local hostServerTicket = "abc123"`,
		`local profileRoot = "http://` + loopbackAddr + "/rcc/" + rccProfileToken("store") + `/"`,
		`game:GetService("DataStoreService"):SetPersistenceToken("store")`,
		"local ticket = admittedTicket(player)",
		"placeId = 42, serverTicket = hostServerTicket",
		`game:HttpPostAsync(url .. "/api/game/friends", body, "application/json")`,
		`remote.Parent = game:GetService("RobloxReplicatedStorage")`,
	} {
		if i := strings.Index(script, fragment); i < 0 || i >= start {
			t.Errorf("missing friend service configuration before server start: %s", fragment)
		}
	}

	for _, p := range hostPlaceholders {
		if strings.Contains(script, p) {
			t.Errorf("%s was left in the composed host script", p)
		}
	}
}

func TestHostScriptConfiguresConsoleBeforeLoadingPlace(t *testing.T) {
	script := hostScriptFor({
		Domain: "fallback.dev",
	}, serveLoadscript, 42, "tok", "store")
	base := strings.Index(script, `local url = "https://mercs.dev"`)
	configure := strings.Index(script, `game:GetService("ContentProvider"):SetBaseUrl(url)`)

	if load := strings.Index(script, "game:Load("); base < 0 || configure <= base || load <= configure {
		t.Fatal("RCC must set the console permission base URL from the Site before loading the place")
	}
}

func TestHostScriptEscapesPlaceTicket(t *testing.T) {
	const serve string = `i:SetPing("https://mercs.dev/game/serverpresence?ticket=a%2Bb%26c%3D",30)`

	if script := hostScriptFor({
		Domain: "mercs.dev",
	}, serve, 42, "tok", "store"); !strings.Contains(script, `game:Load("https://mercs.dev/asset/?id=42&serverTicket=a%2Bb%26c%3D")`) {
		t.Error("map request did not preserve the encoded ticket")
	}
}

func TestHostScriptFallsBackToDomain(t *testing.T) {
	if script := hostScriptFor({
		Domain: "fallback.dev",
	}, "no url here", 42, "tok", "store"); !strings.Contains(script, `"https://fallback.dev/asset/?id=42"`) {
		t.Errorf("without a serve base, the domain is used")
	}
}

func TestHostScriptFillsEveryPlaceholder(t *testing.T) {
	script := hostScriptFor({
		Domain: "mercs.dev",
	}, serveLoadscript, 42, "tok", "store")

	for _, p := range hostPlaceholders {
		if strings.Contains(script, p) {
			t.Errorf("%s was left in the host script", p)
		}
	}
}

func TestHostScriptMapNoneSkipsTheMap(t *testing.T) {
	cfg := config{
		Domain: "mercs.dev",
		MapLocation: "none",
		MapOverride: true,
	}
	script := hostScriptFor(cfg, serveLoadscript, 42, "tok", "store")
	// the script's own guard, "if _MAP_LOCATION ~= "" then", becomes this once the map is empty
	if !strings.Contains(script, `if "" ~= "" then`) {
		t.Fatalf("the map guard does not see an empty map location")
	}

	if strings.Contains(script, "asset/?id=42") {
		t.Errorf("map=none still loads the default map")
	}
}

func TestHostScriptMapOverrideIsVerbatim(t *testing.T) {
	cfg := config{
		Domain: "mercs.dev",
		MapLocation: "https://example.com/map.rbxl",
		MapOverride: true,
	}

	if script := hostScriptFor(cfg, serveLoadscript, 42, "tok", "store"); !strings.Contains(script, `"https://example.com/map.rbxl"`) {
		t.Errorf("the override map is not used verbatim")
	}
}

func TestHostScriptMapOverrideUsesLuaSafeQuoting(t *testing.T) {
	const location string = "https://example.com/café/ma\"p\n.rbxl"

	script := hostScriptFor({
		Domain: "mercs.dev",
		MapLocation: location,
		MapOverride: true,
	}, serveLoadscript, 42, "tok", "store")
	if !strings.Contains(script, "game:Load("+luaQuote(location)+")") {
		t.Errorf("host script does not carry the Lua-quoted map location:\n%s", script)
	}

	if strings.Contains(script, `\u00e9`) || strings.Contains(script, `\x`) {
		t.Errorf("host script contains a Go-only escape for the map location:\n%s", script)
	}
}

func TestHostScriptReadsTheBaseFromAnyQuoting(t *testing.T) {
	const presence string = `Visit:SetPing("https://site.example/game/serverpresence?ticket=abc123",30)`

	for name, line := range map[string]string{
		"minified": `end end game:Shutdown()end local l,m='https://'.."mercs.dev","https://mercs.dev/game/42"`,
		"minified across lines": "'NetworkServer','https://'..\n\"mercs.dev\",\"https://mercs.dev/game/42\"",
		"single quotes": "local url='https://'..'mercs.dev'",
		"source": `local url = "https://" .. "mercs.dev" -- can't use the BaseUrl module`,
		"with a port": `local l,m='https://'.."mercs.dev:8443",""`,
	} {
		t.Run(name, func(t *testing.T) {
			want := "https://mercs.dev/asset/?id=42&"

			if name == "with a port" {
				want = "https://mercs.dev:8443/asset/?id=42&"
			}

			if script := hostScriptFor({
				Domain: "fallback.dev",
			}, line+" "+presence, 42, "tok", "store"); !strings.Contains(script, want) || strings.Contains(script, "fallback.dev") {
				t.Errorf("the base URL was not read from %q", line)
			}
		})
	}
}

func TestHostScriptRejectsUnsafeBaseURLFromServe(t *testing.T) {
	const injected string = `local url = "https://" .. "evil.example.com; os.execute('x')"
Visit:SetPing("https://mercs.dev/game/serverpresence?ticket=abc123", 30)`

	script := hostScriptFor({
		Domain: "mercs.dev",
	}, injected, 42, "tok", "store")
	if strings.Contains(script, "evil.example.com") || strings.Contains(script, "os.execute") {
		t.Errorf("host script carried an unsafe base URL from the serve script:\n%s", script)
	}

	if !strings.Contains(script, `"https://mercs.dev/asset/?id=42&serverTicket=abc123"`) {
		t.Errorf("host script did not fall back to the configured domain:\n%s", script)
	}
}

func TestHostScriptTakesBaseAndPresenceFromServe(t *testing.T) {
	script := hostScriptFor({
		Domain: "fallback.dev",
	}, serveLoadscript, 42, "tok", "store")
	if !strings.Contains(script, `"https://mercs.dev/asset/?id=42&serverTicket=abc123"`) {
		t.Errorf("map location did not use the serve script's base")
	}

	if !strings.Contains(script, `Visit:SetPing("https://mercs.dev/game/serverpresence?ticket=abc123", 30)`) {
		t.Errorf("presence ping was not carried over")
	}

	if !strings.Contains(script, `local hostServerTicket = "abc123"`) {
		t.Errorf("server ticket was not carried over")
	}
}

func TestHostScriptUsesTheLoopbackHostping(t *testing.T) {
	if script := hostScriptFor({
		Domain: "mercs.dev",
	}, serveLoadscript, 42, "tok", "store"); !strings.Contains(script, "http://127.0.0.1:64990/hostping/42/tok") {
		t.Errorf("host script does not report to the loopback hostping route")
	}
}

func TestHostedPlacesIgnoreLegacyRigHeaders(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Mercury-R15-Username", "LegacyTester")
		w.Header().Set("X-Mercury-Rig", "R15")
		w.Write([]byte(serveLoadscript))
	}))

	defer site.Close()

	o := testOrbiter(t)
	o.cfg.SiteURL = site.URL

	script, err := o.composeHostScript(42, "tok", {
		token: "store",
		launch: "launch",
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, forbidden := range []string{"LegacyTester", "R15", "r15Tester"} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("unexpected rig override in host script: %s", forbidden)
		}
	}

	if universe := strings.Index(script, "game:SetUniverseId(42)"); universe < 0 || strings.Index(script, "game:Load(") <= universe || !strings.Contains(script, "peer:ApproveMercuryPlayer(id, name)") || !strings.Contains(script, "NetworkServer:RequireMercuryAdmission()") {
		t.Fatal("missing universe setup or join validation")
	}
}

func TestLuaQuoteEscapesForLua51(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{
			in: "https://example.com/map.rbxl",
			want: `"https://example.com/map.rbxl"`,
		},
		{
			in: "https://example.com/café/地図.rbxl",
			want: `"https://example.com/café/地図.rbxl"`,
		},
		{
			in: `a"b\c`,
			want: `"a\"b\\c"`,
		},
		{
			in: "line1\nline2\ttab\x00nul\x7fdel",
			want: `"line1\nline2\ttab\000nul\127del"`,
		},
	}

	for _, tc := range cases {
		got := luaQuote(tc.in)
		if got != tc.want {
			t.Errorf("luaQuote(%q) = %s, want %s", tc.in, got, tc.want)
		}

		if strings.Contains(got, `\u`) || strings.Contains(got, `\x`) {
			t.Errorf("luaQuote(%q) used a Go-only escape: %s", tc.in, got)
		}
	}
}
