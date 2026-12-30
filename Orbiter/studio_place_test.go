package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStudioMapHandoff(t *testing.T) {
	for _, mode := range []string{"local", "legacy", "denied", "html"} {
		t.Run(mode, func(t *testing.T) {
			exe := testStudioPath(t)
			place := []byte(`<roblox version="4"></roblox>`)
			site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+testKey {
					t.Error("missing key")
					w.WriteHeader(403)

					return
				}

				switch r.URL.Path {
				case "/game/4/serve":
					if r.Header.Get("X-Mercury-Studio-Job") != "studio-test" || r.Header.Get(launchHeader) != "launch-test" {
						t.Error("missing Studio DataStore job")
					}

					name := r.Header.Get("X-Mercury-Studio-Map")
					if !strings.HasPrefix(name, "studio-map-") || !strings.HasSuffix(name, ".rbxl") {
						t.Error("invalid name")
					}

					if mode == "legacy" {
						w.Write([]byte(testStudioBody))
						return
					}

					w.Write([]byte(testStudioBody + "game:Load('rbxasset://" + name + "')"))
				case "/game/4":
					switch mode {
					case "local":
						w.Write(place)
					case "html":
						w.Write([]byte("<html>Sign in</html>"))
					case "denied":
						w.WriteHeader(403)
					default:
						t.Error("unexpected download")
					}
				default:
					t.Error("unexpected path")
				}
			}))

			defer site.Close()

			o := testOrbiter(t)
			o.cfg.SiteURL = site.URL
			script, path, err := o.prepareStudioPlace(exe, 4, {
				token: "studio-test",
				launch: "launch-test",
			})

			switch mode {
			case "local":
				if err != nil {
					t.Fatal(err)
				}

				if body, e := os.ReadFile(path); e != nil || !bytes.Equal(body, place) || !bytes.Contains(script, []byte("rbxasset://"+filepath.Base(path))) {
					t.Fatal("map mismatch")
				}

				s := gameserver{
					studioMapFile: path,
				}

				s.removeStudioFiles()
			case "legacy":
				if err != nil || path != "" || string(script) != testStudioBody {
					t.Fatal("legacy script changed")
				}
			default:
				if err == nil || path != "" {
					t.Fatal("invalid response accepted")
				}

				if mode == "denied" && !strings.Contains(err.Error(), "HTTP 403") {
					t.Fatal(err)
				}
			}

			files, err := os.ReadDir(filepath.Join(filepath.Dir(exe), "content"))
			if err != nil || len(files) != 0 {
				t.Fatal("temporary map left behind", err)
			}
		})
	}
}
