package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func group2Server(t *testing.T) *Server {
	t.Helper()
	t.Setenv("GPSDR_SECURITY_DIR", t.TempDir())
	r, err := NewRuntime(t.TempDir(), "http://127.0.0.1:8073/", true)
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(r, fstest.MapFS{}, "127.0.0.1", 8073, "remote-test-token")
	s.SetLocalAuthentication(strings.Repeat("local-fixture-", 4))
	return s
}
func TestGroup2LocalAndProxyAuthorization(t *testing.T) {
	s := group2Server(t)
	for _, c := range []struct {
		name, peer, host, remote, local, forward string
		want                                     int
	}{
		{"LAN needs auth", "192.0.2.1:8", "192.0.2.2:8073", "", "", "", 401},
		{"loopback needs auth", "127.0.0.1:8", "127.0.0.1:8073", "", "", "", 401},
		{"proxy without metadata", "127.0.0.1:8", "127.0.0.1:8073", "", "", "", 401},
		{"authenticated LAN", "192.0.2.1:8", "radio.example", "remote-test-token", "", "", 200},
		{"authenticated proxy", "127.0.0.1:8", "radio.example", "remote-test-token", "", "https", 200},
		{"local explicit", "127.0.0.1:8", "127.0.0.1:8073", "", s.localToken, "", 200},
		{"local token on LAN", "192.0.2.1:8", "127.0.0.1:8073", "", s.localToken, "", 401},
		{"local token foreign Host", "127.0.0.1:8", "evil.example", "", s.localToken, "", 401},
		{"local token via proxy", "127.0.0.1:8", "127.0.0.1:8073", "", s.localToken, "https", 401},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "http://"+c.host+"/api/status", nil)
			r.RemoteAddr = c.peer
			r.Header.Set("X-GP-SDR-Token", c.remote)
			r.Header.Set("X-GP-SDR-Local-Token", c.local)
			if c.forward != "" {
				r.Header.Set("X-Forwarded-Proto", c.forward)
			}
			w := httptest.NewRecorder()
			s.Handler().ServeHTTP(w, r)
			if w.Code != c.want {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
		})
	}
	// A proxy knowing the automation token still has no local privilege.
	for _, forward := range []bool{false, true} {
		r := httptest.NewRequest("PUT", "http://127.0.0.1:8073/api/storage/policy", strings.NewReader(`{}`))
		r.RemoteAddr = "127.0.0.1:8"
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-GP-SDR-Token", "remote-test-token")
		if forward {
			r.Header.Set("Forwarded", "for=192.0.2.1")
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("proxy acquired local privilege: %d", w.Code)
		}
	}
}
func TestGroup2LocalBootstrapAndOrigin(t *testing.T) {
	s := group2Server(t)
	form := url.Values{"credential": {s.localToken}, "display": {"touch"}}
	r := httptest.NewRequest("POST", "http://127.0.0.1:8073/api/auth/local", strings.NewReader(form.Encode()))
	r.RemoteAddr = "127.0.0.1:8"
	r.Header.Set("Origin", "null")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 303 {
		t.Fatalf("bootstrap failed %d %s", w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("local cookie unprotected")
	}
	for _, origin := range []string{"http://127.0.0.1:8073", "https://evil.example", "null", "http://127.0.0.1:9999"} {
		r = httptest.NewRequest("POST", "http://127.0.0.1:8073/api/control/stop", strings.NewReader(`{}`))
		r.RemoteAddr = "127.0.0.1:8"
		r.AddCookie(cookie)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		w = httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		want := 403
		if origin == "http://127.0.0.1:8073" {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("origin %s got %d", origin, w.Code)
		}
	}
	// Bootstrap does not grant access without its credential, even on loopback.
	r = httptest.NewRequest("POST", "http://127.0.0.1:8073/api/auth/local", strings.NewReader("credential=wrong"))
	r.RemoteAddr = "127.0.0.1:8"
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "null")
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("invalid bootstrap accepted")
	}
}
func TestGroup2BodyTypesAndTrailingValues(t *testing.T) {
	s := group2Server(t)
	for _, c := range []struct {
		content, body string
		want          int
	}{{"text/plain", `{}`, 415}, {"application/json", `{} {}`, 400}, {"application/json", strings.Repeat(" ", 1_000_001), 413}} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:8073/api/control/start", strings.NewReader(c.body))
		r.Header.Set("X-GP-SDR-Token", "remote-test-token")
		r.Header.Set("Content-Type", c.content)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != c.want {
			t.Fatalf("type/size check got %d want %d: %s", w.Code, c.want, w.Body.String())
		}
	}
}
func TestGroup2TrustedHTTPSProxy(t *testing.T) {
	s := group2Server(t)
	t.Setenv("GPSDR_TRUSTED_PROXIES", "192.0.2.4/32")
	hash, _ := NewPasswordHash("group-two-fixture-password")
	if err := s.SetPasswordAuthentication(hash, true); err != nil {
		t.Fatal(err)
	}
	for _, peer := range []string{"192.0.2.4:22", "192.0.2.5:22", "127.0.0.1:22"} {
		r := httptest.NewRequest("POST", "http://radio.example/api/auth/login", strings.NewReader(`{"password":"group-two-fixture-password"}`))
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", "https://radio.example")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		want := 403
		if peer == "192.0.2.4:22" {
			want = 200
		}
		if w.Code != want {
			t.Fatalf("proxy %s got %d", peer, w.Code)
		}
	}
}
func TestGroup2ImportedIdentifiersAndReferences(t *testing.T) {
	store, err := NewProfileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	malicious := `legacy" ><img src=x onerror="fixture">`
	p := ScanProfile{SchemaVersion: 1, ID: malicious, Name: "untrusted fixture", Channels: []ChannelDefinition{{ID: malicious, Name: "channel", FrequencyHz: 145e6, BandwidthHz: 12500}}, P25Systems: []P25SystemConfig{{ID: malicious, Name: "system", ControlChannelsHz: []float64{145e6}}}, DeviceAssignments: []DeviceAssignment{{ID: malicious, Target: &malicious}}}
	data, _ := json.Marshal(p)
	got, err := store.Import(data)
	if err != nil {
		t.Fatal(err)
	}
	if !safeInternalID(got.ID) || !safeInternalID(got.Channels[0].ID) || !safeInternalID(got.P25Systems[0].ID) || *got.DeviceAssignments[0].Target != got.P25Systems[0].ID {
		t.Fatal("IDs were unsafe or target remapping failed")
	}
	p.P25Systems = append(p.P25Systems, p.P25Systems[0])
	data, _ = json.Marshal(p)
	if _, err := store.Import(data); err == nil {
		t.Fatal("ambiguous duplicate system IDs accepted")
	}
	// Existing legacy files stay visible and byte-for-byte unchanged on load.
	p.P25Systems = p.P25Systems[:1]
	p.ID = `legacy" quote`
	data, _ = json.Marshal(p)
	path := filepath.Join(store.dir, p.ID+".json")
	os.WriteFile(path, data, 0600)
	reopened, err := NewProfileStore(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reopened.Get(p.ID); !ok {
		t.Fatal("legacy profile disappeared")
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(data, after) {
		t.Fatal("startup rewrote a legacy profile")
	}
}
