package releasepolicy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestBoundedAuthenticatedDownloads(t *testing.T) {
	for _, scenario := range []string{"valid", "bad-signature", "oversize-manifest", "oversize-package", "redirect-downgrade", "mutated-package"} {
		t.Run(scenario, func(t *testing.T) {
			envelope, p, _, _, path := fixture(t)
			archive, _ := os.ReadFile(path)
			var archiveRequests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/manifest":
					switch scenario {
					case "bad-signature":
						envelope = []byte(`{"payload":"e30=","signature":"bad"}`)
					case "oversize-manifest":
						w.(http.Flusher).Flush()
						envelope = []byte(strings.Repeat("x", int(metadataLimit+10)))
					case "redirect-downgrade":
						http.Redirect(w, r, "http://127.0.0.1/package", http.StatusFound)
						return
					}
					w.Write(envelope)
				case "/package":
					archiveRequests.Add(1)
					if scenario == "oversize-package" {
						w.(http.Flusher).Flush()
						w.Write(append(archive, []byte(strings.Repeat("x", 1<<20))...))
						return
					}
					if scenario == "mutated-package" {
						archive[0] ^= 1
					}
					w.Write(archive)
				}
			}))
			defer server.Close()
			directory := t.TempDir()
			c, e := DownloadRelease(server.Client(), server.URL+"/manifest", server.URL+"/package", directory, p)
			if scenario == "valid" {
				if e != nil || VerifyArchive(filepath.Join(directory, "package.zip"), c) != nil {
					t.Fatal("valid signed download rejected", e)
				}
			} else {
				if e == nil {
					t.Fatal("invalid download accepted")
				}
				if _, e := os.Stat(filepath.Join(directory, "package.zip")); !os.IsNotExist(e) {
					t.Fatal("partial package retained")
				}
				if (scenario == "bad-signature" || scenario == "oversize-manifest" || scenario == "redirect-downgrade") && archiveRequests.Load() != 0 {
					t.Fatal("archive contacted before manifest authentication")
				}
			}
		})
	}
}

func TestCheckAuthenticatesExactFeedAsset(t *testing.T) {
	envelope, p, _, m, _ := fixture(t)
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest" {
			w.Write(envelope)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"tag_name": "v" + m.Version, "assets": []map[string]string{{"name": p.Artifact, "browser_download_url": server.URL + "/package"}, {"name": "release-manifest.json", "browser_download_url": server.URL + "/manifest"}}})
	}))
	defer server.Close()
	c, e := CheckRelease(server.Client(), server.URL+"/latest", p)
	if e != nil || c.Manifest.Version != m.Version || c.Artifact.Name != p.Artifact {
		t.Fatal(c, e)
	}
	p.Current = m.Version
	if _, e = CheckRelease(server.Client(), server.URL+"/latest", p); e == nil {
		t.Fatal("feed replay accepted")
	}
}
