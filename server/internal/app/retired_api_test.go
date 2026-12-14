package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

type retiredRequestBody struct {
	t *testing.T
}

func (b retiredRequestBody) Read([]byte) (int, error) {
	b.t.Error("retired route read the request body")
	return 0, errors.New("unexpected request body read")
}

func TestRetiredAPINamespaces(t *testing.T) {
	dataDirectory := t.TempDir()
	legacyFiles := map[string]string{
		"Data/relay-output.json":                 `{"volume":0.4}`,
		"Recordings/preserved.wav":               "receive audio fixture",
		"Transmit/audio/preserved.wav":           "historical waveform fixture",
		"Transmit/fixtures/preserved.truth.json": `{"id":"fixture"}`,
		"Transmit/iq/preserved.cs8":              "\x80\x7f",
	}
	for name, content := range legacyFiles {
		path := filepath.Join(dataDirectory, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tools := t.TempDir()
	marker := filepath.Join(tools, "process-started")
	t.Setenv("GPSDR_HELPERS", tools)
	t.Setenv("PATH", tools)
	t.Setenv("GPSDR_TEST_RETIRED_PROCESS_MARKER", marker)
	for _, tool := range []string{"hackrf_info", "hackrf_transfer", "SoapySDRUtil", "gpsdr-soapy", "python3", "pactl", "parec", "aplay"} {
		script := "#!/bin/sh\nprintf started > \"$GPSDR_TEST_RETIRED_PROCESS_MARKER\"\n"
		if err := os.WriteFile(filepath.Join(tools, tool), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	runtimeState := &Runtime{dataDirectory: dataDirectory}
	server := NewServer(runtimeState, fstest.MapFS{}, "127.0.0.1", 8073, "remote-test-token")
	server.SetLocalAuthentication(strings.Repeat("local-fixture-", 4))
	starting := NewServer(nil, fstest.MapFS{}, "127.0.0.1", 8073, "remote-test-token")
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/api/transmit/status"},
		{http.MethodGet, "/api/transmit/fixtures"},
		{http.MethodPost, "/api/transmit/upload"},
		{http.MethodPost, "/api/transmit"},
		{http.MethodPost, "/api/transmit/stop"},
		{http.MethodGet, "/api/relay"},
		{http.MethodPut, "/api/relay"},
		{http.MethodPut, "/api/relay/system-audio"},
		{http.MethodPut, "/api/relay/speaker-mute"},
		{http.MethodPut, "/api/relay/volume"},
		{http.MethodPost, "/api/relay/start"},
		{http.MethodPost, "/api/relay/stop"},
		{http.MethodOptions, "/api/transmit/"},
		{http.MethodPatch, "/api/relay/unknown/path"},
		{http.MethodGet, "/api/transmit/../status"},
		{http.MethodGet, "/api/relay%2funknown"},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			for _, check := range []struct {
				name   string
				server *Server
				token  string
				want   int
			}{
				{name: "unauthenticated", server: server, want: http.StatusUnauthorized},
				{name: "token", server: server, token: "remote-test-token", want: http.StatusGone},
				{name: "local", server: server, want: http.StatusGone},
				{name: "starting", server: starting, token: "remote-test-token", want: http.StatusGone},
			} {
				t.Run(check.name, func(t *testing.T) {
					req := httptest.NewRequest(route.method, "http://127.0.0.1:8073"+route.path, retiredRequestBody{t})
					req.ContentLength = 80 << 20
					req.Header.Set("Content-Type", "multipart/form-data")
					req.Header.Set("X-GP-SDR-Token", check.token)
					if check.name == "local" {
						req.RemoteAddr = "127.0.0.1:12345"
						req.Header.Set("X-GP-SDR-Local-Token", server.localToken)
					}
					response := httptest.NewRecorder()
					check.server.Handler().ServeHTTP(response, req)
					if response.Code != check.want {
						t.Fatalf("got %d, want %d: %s", response.Code, check.want, response.Body.String())
					}
					if check.want == http.StatusGone {
						var result struct {
							Code string `json:"code"`
						}
						if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Code != "receive_only" {
							t.Fatalf("missing receive-only result: %s", response.Body.String())
						}
					}
				})
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/api/relay/start", retiredRequestBody{t})
	req.Header.Set("X-GP-SDR-Token", "remote-test-token")
	req.Header.Set("Origin", "https://foreign.example")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, req)
	if response.Code != http.StatusForbidden {
		t.Fatalf("retired route bypassed origin checks: %d", response.Code)
	}

	observedFiles := map[string]string{}
	err := fs.WalkDir(os.DirFS(dataDirectory), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch path {
			case ".", "Data", "Recordings", "Transmit", "Transmit/audio", "Transmit/fixtures", "Transmit/iq":
			default:
				t.Errorf("retired route created directory %q", path)
			}
			return nil
		}
		data, err := os.ReadFile(filepath.Join(dataDirectory, path))
		observedFiles[path] = string(data)
		return err
	})
	if err != nil || !reflect.DeepEqual(observedFiles, legacyFiles) {
		t.Fatalf("retired routes changed persisted files: %v (%v)", observedFiles, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired route invoked a tool or marker check failed: %v", err)
	}
	if !runtimeState.receiverOwnership.idle() {
		t.Fatal("retired route reserved a receiver")
	}
}
