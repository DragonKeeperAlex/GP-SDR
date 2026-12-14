package app

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"testing/fstest"
)

func TestGroup5ReceiveOnlyScopeAndAuthenticatedIdentity(t *testing.T) {
	features := map[string]FeatureScope{}
	for _, f := range featureScope() {
		features[f.ID] = f
	}
	for _, id := range []string{"digital-fpv", "mobile", "themes"} {
		if features[id].State != "held" {
			t.Fatal("prototype was advertised as accepted", id)
		}
	}
	for _, id := range []string{"analog-tx", "relay", "advanced-tx"} {
		if features[id].State != "retired" {
			t.Fatalf("%s is still advertised as a capability", id)
		}
	}
	s := NewServer(&Runtime{}, fstest.MapFS{}, "127.0.0.1", 8073, "fixture-token")
	for _, token := range []string{"", "fixture-token"} {
		req := httptest.NewRequest("GET", "/api/release", nil)
		req.Header.Set("X-GP-SDR-Token", token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if token == "" {
			if w.Code != 401 {
				t.Fatal("release identity escaped authentication")
			}
			continue
		}
		var v map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &v) != nil || v["sourceID"] != "unrecorded" || v["primaryTarget"] != "Mac Pro / Intel macOS" {
			t.Fatal("release identity missing or invented", w.Code, w.Body.String())
		}
	}
}
