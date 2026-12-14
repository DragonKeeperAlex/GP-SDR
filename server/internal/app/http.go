package app

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/binary"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Server struct {
	runtime           *Runtime
	runtimeMu         sync.RWMutex
	web               fs.FS
	localToken        string
	trustedProxies    []*net.IPNet
	token             string
	password          *passwordAuth
	trustProxyHeaders bool
	http              *http.Server
}

func NewServer(runtime *Runtime, web fs.FS, host string, port uint16, token string) *Server {
	s := &Server{runtime: runtime, web: web, token: token}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", s.handleAPI)
	mux.Handle("/", http.FileServer(http.FS(web)))
	dispatch := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Retire the entire namespace before the mux can redirect a legacy
		// path to a cleaned path outside the namespace.
		path := r.URL.Path
		if path == "/api/transmit" || strings.HasPrefix(path, "/api/transmit/") ||
			path == "/api/relay" || strings.HasPrefix(path, "/api/relay/") {
			s.handleRetiredAPI(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	s.http = &http.Server{Addr: fmt.Sprintf("%s:%d", host, port), Handler: s.securityHeaders(dispatch), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 64 << 10}
	return s
}
func (s *Server) Handler() http.Handler { return s.http.Handler }
func (s *Server) ListenAndServe() error { return s.http.ListenAndServe() }
func (s *Server) Close() error          { return s.http.Close() }

// SetPasswordAuthentication enables HTTPS-only browser sign-in. Token access
// remains available for automation and recovery clients.
func (s *Server) SetPasswordAuthentication(encodedHash string, trustProxyHeaders bool) error {
	s.trustProxyHeaders = trustProxyHeaders
	if trustProxyHeaders {
		if err := s.configureTrustedProxies(os.Getenv("GPSDR_TRUSTED_PROXIES")); err != nil {
			return err
		}
	}
	if strings.TrimSpace(encodedHash) == "" {
		return nil
	}
	auth, err := newPasswordAuth(encodedHash)
	if err != nil {
		return err
	}
	s.password = auth
	return nil
}

// SetRuntime makes an already-listening server ready after GP-SDR has restored
// its persisted state. Keeping the static UI available during that work lets a
// touchscreen kiosk reach its main screen without waiting on large journals,
// device probes, or optional decoder/model discovery.
func (s *Server) SetRuntime(runtime *Runtime) {
	if runtime == nil {
		panic("GP-SDR runtime must not be nil")
	}
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	if s.runtime != nil {
		panic("GP-SDR runtime is already set")
	}
	s.runtime = runtime
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}
func (s *Server) authorized(r *http.Request) bool {
	if s.localAuthorized(r) {
		return true
	}
	if s.password != nil && s.password.validSession(r) {
		return true
	}
	provided := r.Header.Get("X-GP-SDR-Token")
	if provided == "" {
		provided = r.URL.Query().Get("token")
	}
	return s.token != "" && provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.token)) == 1
}

// The touchscreen kiosk talks directly to the local server. Trust only a real
// loopback peer so its access token never has to be exposed in Chromium's URL
// or process arguments; every LAN client still needs the configured token.
func isLoopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) handleRetiredAPI(w http.ResponseWriter, r *http.Request) {
	if !s.validateRequestBoundary(w, r) {
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "Sign in is required to use this GP-SDR console.")
		return
	}
	writeJSON(w, http.StatusGone, map[string]any{
		"ok":      false,
		"code":    "receive_only",
		"message": "GP-SDR is receive-only. This endpoint has been retired.",
	})
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	limit := int64(1_000_000)
	if r.URL.Path == "/api/profiles/import-channels" || r.URL.Path == "/api/profiles/import-database" {
		limit = 5_000_000
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if r.ContentLength > limit {
		writeError(w, 413, "Request body is too large.")
		return
	}
	if r.URL.Path == "/api/auth/local" && r.Method == http.MethodPost {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if mediaType != "application/x-www-form-urlencoded" {
			writeError(w, 415, "Local sign-in requires a form.")
			return
		}
		s.handleLocalLogin(w, r)
		return
	}
	if !s.validateRequestBoundary(w, r) {
		return
	}
	if r.URL.Path != "/api/auth/login" && r.URL.Path != "/api/auth/status" && !s.authorized(r) {
		writeError(w, 401, "Sign in is required to use this GP-SDR console.")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		allowed := mediaType == "application/json"
		if r.URL.Path == "/api/profiles/import-channels" || r.URL.Path == "/api/profiles/import-database" {
			allowed = mediaType == "text/csv" || mediaType == "text/tab-separated-values" || mediaType == "text/plain"
		}
		if !allowed {
			writeError(w, 415, "Unsupported request content type.")
			return
		}
	}
	r = r.WithContext(context.WithValue(r.Context(), localAccessContextKey{}, s.localAuthorized(r)))

	if r.URL.Path == "/api/auth/status" && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]bool{"passwordEnabled": s.password != nil, "authenticated": s.authorized(r), "tokenRequired": s.token != ""})
		return
	}
	if r.URL.Path == "/api/auth/login" && r.Method == http.MethodPost {
		s.handlePasswordLogin(w, r)
		return
	}
	if r.URL.Path == "/api/auth/logout" && r.Method == http.MethodPost {
		http.SetCookie(w, &http.Cookie{Name: sessionCookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	if !s.authorized(r) {
		writeError(w, http.StatusUnauthorized, "Sign in is required to use this GP-SDR console.")
		return
	}
	// Keep an early browser request from racing the one-time startup handoff.
	s.runtimeMu.RLock()
	defer s.runtimeMu.RUnlock()
	if s.runtime == nil {
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "GP-SDR is starting. The touchscreen is ready while saved radios, decoders, and models load.")
		return
	}
	defer r.Body.Close()
	path := r.URL.Path
	switch {
	case r.Method == "GET" && path == "/api/storage/recovery":
		writeJSON(w, 200, s.runtime.mediaRecovery)
	case r.Method == "GET" && path == "/api/status":
		writeJSON(w, 200, s.runtime.Status())
	case r.Method == "POST" && path == "/api/system/display":
		var request struct {
			Action string `json:"action"`
		}
		if !decodeBody(w, r, &request) {
			return
		}
		if err := RequestDisplaySession(request.Action); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "scheduled", "action": request.Action})
	case r.Method == "POST" && path == "/api/system/power":
		var request struct {
			Action string `json:"action"`
		}
		if !decodeBody(w, r, &request) {
			return
		}
		if err := RequestSystemPower(request.Action); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"state": "scheduled", "action": request.Action})
	case r.Method == "GET" && path == "/api/explore":
		data := buildExploreData(s.runtime.Events.exploreSnapshot(), s.runtime.Profiles.All(), r)
		byID := map[string]MapperFrequencyRecord{}
		for _, record := range s.runtime.mapper.RecordSnapshot() {
			if record.ScopeVersion == 2 {
				byID[record.ID] = record
			}
		}
		for i := range data.Rows {
			if record, ok := byID[data.Rows[i].Key]; ok {
				checks, hits := record.HourlyChecks, record.HourlyHits
				data.Rows[i].ObservedChecks = &checks
				data.Rows[i].SamplingHits = &hits
			}
		}
		writeJSON(w, 200, data)
	case r.Method == "GET" && path == "/api/explore/captures":
		items := []TransmissionEvent{}
		for _, event := range s.runtime.Events.exploreSnapshot() {
			if !event.Simulated && exploreKey(event) == r.URL.Query().Get("key") && len(items) < 50 {
				items = append(items, event)
			}
		}
		writeJSON(w, 200, items)
	case r.Method == "GET" && path == "/api/release":
		writeJSON(w, 200, deliveryStatus())
	case r.Method == "GET" && path == "/api/capabilities":
		writeJSON(w, 200, measurementCapabilities())
	case r.Method == "GET" && path == "/api/devices":
		writeJSON(w, 200, s.runtime.Devices())
	case r.Method == "PUT" && path == "/api/devices/pluto-transport":
		var request struct {
			DeviceID string `json:"deviceID"`
			URI      string `json:"uri"`
		}
		if !decodeBody(w, r, &request) {
			return
		}
		result, err := s.runtime.SetPlutoTransport(request.DeviceID, request.URI)
		writeResult(w, result, err, 200)
	case r.Method == "GET" && path == "/api/calibrations":
		writeJSON(w, 200, s.runtime.Calibrations())
	case r.Method == "POST" && path == "/api/calibrations/auto":
		var request CalibrationRequest
		if !decodeBody(w, r, &request) {
			return
		}
		result, err := s.runtime.AutoCalibrate(request)
		writeResult(w, result, err, 200)
	case r.Method == "PUT" && path == "/api/calibrations":
		var calibration DeviceCalibration
		if !decodeBody(w, r, &calibration) {
			return
		}
		result, err := s.runtime.SaveCalibration(calibration)
		writeResult(w, result, err, 200)
	case r.Method == "DELETE" && path == "/api/calibrations":
		if err := s.runtime.DeleteCalibration(r.URL.Query().Get("deviceID")); err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, map[string]bool{"ok": true})
		}
	case r.Method == "GET" && path == "/api/calibrations/characterization":
		writeJSON(w, 200, s.runtime.CharacterizationStatus())
	case r.Method == "POST" && path == "/api/calibrations/characterization/start":
		var request CharacterizationRequest
		if !decodeBody(w, r, &request) {
			return
		}
		result, err := s.runtime.StartCharacterization(request)
		writeResult(w, result, err, http.StatusAccepted)
	case r.Method == "POST" && path == "/api/calibrations/characterization/stop":
		writeJSON(w, 200, s.runtime.StopCharacterization())
	case r.Method == "DELETE" && path == "/api/calibrations/characterization":
		if err := s.runtime.ClearCharacterization(); err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, s.runtime.CharacterizationStatus())
		}
	case r.Method == "GET" && path == "/api/calibrations/characterization/export":
		data, err := s.runtime.CharacterizationCSV()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Receiver-Characterization.csv")
		_, _ = w.Write(data)
	case r.Method == "POST" && path == "/api/devices/refresh":
		s.runtime.Refresh()
		writeJSON(w, 200, s.runtime.Devices())
	case r.Method == "GET" && path == "/api/remote-receivers":
		writeJSON(w, 200, s.runtime.RemoteReceivers())
	case r.Method == "PUT" && path == "/api/remote-receivers":
		var receiver RemoteReceiver
		if !decodeBody(w, r, &receiver) {
			return
		}
		result, err := s.runtime.SaveRemoteReceiver(receiver)
		writeResult(w, result, err, 200)
	case r.Method == "DELETE" && path == "/api/remote-receivers":
		if err := s.runtime.DeleteRemoteReceiver(r.URL.Query().Get("id")); err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, map[string]bool{"ok": true})
		}
	case r.Method == "GET" && path == "/api/decoders":
		writeJSON(w, 200, s.runtime.Decoders())
	case r.Method == "GET" && path == "/api/integrations":
		overview := s.runtime.Integrations()
		overview.RadioReference.CanManage = overview.RadioReference.CanManage && requestIsLocal(r)
		writeJSON(w, 200, overview)
	case r.Method == "GET" && path == "/api/local-ai":
		status := s.runtime.LocalAIStatus()
		status.CanManage = requestIsLocal(r)
		writeJSON(w, 200, status)
	case r.Method == "PUT" && path == "/api/local-ai/compute":
		var selection struct {
			Mode string `json:"mode"`
		}
		if !decodeBody(w, r, &selection) {
			return
		}
		status, err := s.runtime.localAI.SetComputeMode(selection.Mode)
		if err == nil {
			status = s.runtime.LocalAIStatus()
		}
		status.CanManage = requestIsLocal(r)
		writeResult(w, status, err, 200)
	case r.Method == "PUT" && path == "/api/local-ai":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "Local model settings can only be changed from the GP-SDR computer.")
			return
		}
		var config LocalAIConfig
		if !decodeBody(w, r, &config) {
			return
		}
		status, err := s.runtime.UpdateLocalAI(config)
		writeResult(w, status, err, 200)
	case r.Method == "GET" && path == "/api/local-ai/benchmark":
		writeJSON(w, 200, s.runtime.LocalAIBenchmark())
	case r.Method == "POST" && path == "/api/local-ai/benchmark":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "Model benchmarks can only be started from the GP-SDR computer.")
			return
		}
		var body struct {
			Models []string `json:"models"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		status, err := s.runtime.StartLocalAIBenchmark(body.Models)
		writeResult(w, status, err, http.StatusAccepted)
	case r.Method == "GET" && path == "/api/local-ai/learning":
		writeJSON(w, 200, s.runtime.LearningStatus())
	case r.Method == "GET" && path == "/api/local-ai/classifier":
		writeJSON(w, 200, s.runtime.RFClassifierStatus())
	case r.Method == "POST" && path == "/api/local-ai/classifier/train":
		result, err := s.runtime.TrainRFClassifier()
		writeResult(w, result, err, http.StatusAccepted)
	case r.Method == "GET" && path == "/api/local-ai/deep-queue/status":
		writeJSON(w, 200, s.runtime.deepQueue.summary())
	case r.Method == "GET" && path == "/api/local-ai/deep-queue":
		writeJSON(w, 200, s.runtime.DeepAnalysisQueue())
	case r.Method == "POST" && path == "/api/local-ai/deep-queue":
		var body struct {
			EventID string `json:"eventID"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		result, added, err := s.runtime.EnqueueDeepAnalysis(body.EventID)
		if err == nil {
			writeJSON(w, http.StatusAccepted, map[string]any{"job": result, "added": added})
		} else {
			writeError(w, http.StatusBadRequest, err.Error())
		}
	case r.Method == "POST" && path == "/api/local-ai/deep-queue/process":
		var body struct {
			Limit int `json:"limit"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		writeJSON(w, http.StatusAccepted, s.runtime.ProcessDeepAnalysis(r.Context(), body.Limit))
	case r.Method == "DELETE" && path == "/api/local-ai/deep-queue":
		if err := s.runtime.DiscardDeepAnalysis(r.URL.Query().Get("id")); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		}
	case r.Method == "POST" && path == "/api/local-ai/learning":
		var body struct {
			EventID        string `json:"eventID"`
			Modulation     string `json:"modulation"`
			Protocol       string `json:"protocol"`
			Notes          string `json:"notes"`
			RetainCaptures bool   `json:"retainCaptures"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		result, err := s.runtime.ConfirmLearningSample(body.EventID, body.Modulation, body.Protocol, body.Notes, body.RetainCaptures)
		writeResult(w, result, err, http.StatusCreated)
	case r.Method == "PATCH" && path == "/api/local-ai/learning":
		var body struct{ ID, Modulation, Protocol, Notes string }
		if !decodeBody(w, r, &body) {
			return
		}
		result, err := s.runtime.CorrectLearningSample(body.ID, body.Modulation, body.Protocol, body.Notes)
		writeResult(w, result, err, http.StatusOK)
	case r.Method == "GET" && path == "/api/local-ai/learning/export":
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Confirmed-Signal-Training.jsonl")
		_, _ = w.Write(s.runtime.LearningJSONL())
	case r.Method == "GET" && path == "/api/analysis":
		writeJSON(w, 200, s.runtime.DeferredAnalysisStatus())
	case r.Method == "POST" && path == "/api/analysis/retry":
		var body struct {
			IDs []string `json:"ids"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		err := s.runtime.RetryStoredAnalysis(body.IDs)
		writeResult(w, s.runtime.DeferredAnalysisStatus(), err, http.StatusOK)
	case r.Method == "POST" && path == "/api/transcription/retry":
		var body struct {
			IDs []string `json:"ids"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		if len(body.IDs) < 1 || len(body.IDs) > 100 {
			writeError(w, 400, "select between 1 and 100 recordings")
			return
		}
		var err error
		for _, id := range body.IDs {
			if err = s.runtime.analogTranscription.enqueue(id, true); err != nil {
				break
			}
		}
		writeResult(w, s.runtime.DeferredAnalysisStatus(), err, http.StatusOK)
	case r.Method == "POST" && path == "/api/analysis/start":
		var body struct {
			JobID       string `json:"jobID"`
			Concurrency int    `json:"concurrency"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		status, err := s.runtime.StartDeferredAnalysis(body.JobID, body.Concurrency)
		writeResult(w, status, err, http.StatusAccepted)
	case r.Method == "POST" && path == "/api/analysis/stop":
		writeJSON(w, 200, s.runtime.StopDeferredAnalysis())
	case r.Method == "GET" && path == "/api/setup":
		writeJSON(w, 200, s.runtime.Setup())
	case r.Method == "POST" && path == "/api/setup/install":
		var body struct {
			ComponentID string `json:"componentID"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		job, err := s.runtime.Install(body.ComponentID)
		writeResult(w, job, err, http.StatusAccepted)
	case r.Method == "GET" && path == "/api/p25/recordings":
		page, err := s.runtime.Events.P25Recordings(r.URL.Query().Get("q"), r.URL.Query().Get("before"), intQuery(r, "limit", 50))
		s.runtime.p25Transcription.decorate(&page)
		writeResult(w, page, err, http.StatusOK)
	case r.Method == "POST" && path == "/api/p25/transcription/retry":
		if s.runtime.p25Transcription == nil {
			writeError(w, http.StatusServiceUnavailable, "P25 transcription queue unavailable")
			return
		}
		err := s.runtime.p25Transcription.enqueue(r.URL.Query().Get("id"), true)
		writeResult(w, map[string]bool{"queued": err == nil}, err, http.StatusAccepted)
	case r.Method == "GET" && path == "/api/p25/status":
		writeJSON(w, 200, s.runtime.P25Status())
	case r.Method == "GET" && path == "/api/spectrum":
		writeJSON(w, 200, s.runtime.Spectrum(intQuery(r, "bins", 512)))
	case r.Method == "GET" && path == "/api/spectra":
		writeJSON(w, 200, s.runtime.Spectra(intQuery(r, "bins", 512)))
	case r.Method == "GET" && path == "/api/spectrum-analyzer":
		writeJSON(w, 200, s.runtime.SpectrumAnalyzerStatus())
	case r.Method == "POST" && path == "/api/spectrum-analyzer/start":
		var request SpectrumAnalyzerRequest
		if !decodeBody(w, r, &request) {
			return
		}
		result, err := s.runtime.StartSpectrumAnalyzer(request)
		writeResult(w, result, err, http.StatusAccepted)
	case r.Method == "POST" && path == "/api/spectrum-analyzer/stop":
		writeJSON(w, 200, s.runtime.StopSpectrumAnalyzer())
	case r.Method == "POST" && path == "/api/spectrum-analyzer/clear":
		writeJSON(w, 200, s.runtime.ClearSpectrumAnalyzer())
	case r.Method == "GET" && path == "/api/fpv":
		writeJSON(w, 200, s.runtime.FPVStatus())
	case r.Method == "POST" && path == "/api/fpv/start":
		var request FPVReceiverRequest
		if !decodeBody(w, r, &request) {
			return
		}
		result, err := s.runtime.StartFPV(request)
		writeResult(w, result, err, http.StatusAccepted)
	case r.Method == "POST" && path == "/api/fpv/stop":
		writeJSON(w, 200, s.runtime.StopFPV())
	case r.Method == "GET" && path == "/api/fpv/frame":
		s.runtime.ServeFPVFrame(w, r)
	case r.Method == "GET" && path == "/api/storage":
		s.runtime.refreshStorageStatus()
		writeJSON(w, 200, s.runtime.StorageStatus())
	case r.Method == "PUT" && path == "/api/storage/policy":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "Storage cleanup settings can only be changed from the GP-SDR computer.")
			return
		}
		var policy StoragePolicy
		if !decodeBody(w, r, &policy) {
			return
		}
		status, err := s.runtime.UpdateStoragePolicy(policy)
		writeResult(w, status, err, 200)
	case r.Method == "POST" && path == "/api/storage/cleanup":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "Storage cleanup can only run from the GP-SDR computer.")
			return
		}
		status, err := s.runtime.CleanStorageNow()
		writeResult(w, status, err, 200)
	case r.Method == "POST" && path == "/api/tuner/mapper-takeover":
		var request TunerRequest
		if !decodeBody(w, r, &request) {
			return
		}
		preview, err := s.runtime.MapperTakeoverPreview(request)
		if errors.Is(err, errMapperTakeoverConflict) {
			writeError(w, http.StatusConflict, err.Error())
		} else {
			writeResult(w, preview, err, http.StatusOK)
		}
	case r.Method == "POST" && path == "/api/tuner/start":
		var request TunerRequest
		if !decodeBody(w, r, &request) {
			return
		}
		if err := s.runtime.Tune(request); errors.Is(err, errMapperTakeoverConflict) {
			writeError(w, http.StatusConflict, err.Error())
		} else if err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, s.runtime.Status())
		}
	case r.Method == "POST" && path == "/api/tuner/stop":
		s.runtime.Stop()
		writeJSON(w, 200, s.runtime.Status())
	case r.Method == "GET" && path == "/api/radioreference/nearby":
		zipCode, zipErr := strconv.Atoi(r.URL.Query().Get("zip"))
		radius, radiusErr := strconv.ParseFloat(r.URL.Query().Get("radius"), 64)
		if zipErr != nil || radiusErr != nil {
			writeError(w, 400, "ZIP code and range are required.")
			return
		}
		result, err := s.runtime.RadioReferenceNearby(zipCode, radius)
		writeResult(w, result, err, 200)
	case r.Method == "PUT" && path == "/api/radioreference/credentials":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "RadioReference credentials can only be changed from the local GP-SDR computer.")
			return
		}
		var credentials RadioReferenceCredentialUpdate
		if !decodeBody(w, r, &credentials) {
			return
		}
		result, err := s.runtime.SaveRadioReferenceCredentials(credentials)
		writeResult(w, result, err, 200)
	case r.Method == "DELETE" && path == "/api/radioreference/credentials":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "RadioReference credentials can only be changed from the local GP-SDR computer.")
			return
		}
		result, err := s.runtime.ClearRadioReferenceCredentials()
		writeResult(w, result, err, 200)
	case r.Method == "GET" && path == "/api/range-sync":
		writeJSON(w, 200, s.runtime.RangeSyncStatus())
	case r.Method == "GET" && path == "/api/local-database":
		status := s.runtime.LocalDatabaseStatus()
		status.CanManage = requestIsLocal(r)
		if !status.CanManage {
			status.Folder = ""
		}
		writeJSON(w, 200, status)
	case r.Method == "PUT" && path == "/api/local-database":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "The local database folder can only be changed from the GP-SDR computer.")
			return
		}
		var body struct {
			Folder string `json:"folder"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		status, err := s.runtime.SetLocalDatabaseFolder(body.Folder)
		status.CanManage = true
		writeResult(w, status, err, 200)
	case r.Method == "POST" && path == "/api/local-database/scan":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "The local database folder can only be scanned from the GP-SDR computer.")
			return
		}
		status := s.runtime.ScanLocalDatabase()
		status.CanManage = true
		writeJSON(w, 200, status)
	case r.Method == "PUT" && path == "/api/range-sync":
		var config RangeSyncConfig
		if !decodeBody(w, r, &config) {
			return
		}
		status, err := s.runtime.UpdateRangeSync(config)
		writeResult(w, status, err, 200)
	case r.Method == "POST" && path == "/api/range-sync/now":
		writeJSON(w, 200, s.runtime.SyncRangesNow())
	case r.Method == "GET" && path == "/api/mapper/records.csv":
		q := r.URL.Query()
		page, err := s.runtime.mapper.QueryRecords(MapperRecordQuery{JobID: q.Get("job"), Search: q.Get("q"), State: q.Get("state"), Sort: "frequency", All: true})
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=gp-sdr-observations.csv")
		writer := csv.NewWriter(w)
		writer.Write([]string{"record_id", "frequency_hz", "name", "hits", "checks", "hit_fraction", "location", "system", "site"})
		for _, record := range page.Records {
			label := ""
			if record.Location != nil {
				label = record.Location.Label
			}
			writer.Write([]string{safeSpreadsheetText(record.ID), fmt.Sprint(record.FrequencyHz), safeSpreadsheetText(record.Name), strconv.Itoa(record.Hits), strconv.Itoa(record.Checks), fmt.Sprint(record.Occupancy), safeSpreadsheetText(label), safeSpreadsheetText(record.ScopeSystem), safeSpreadsheetText(record.ScopeSite)})
		}
		writer.Flush()
	case r.Method == "GET" && path == "/api/mapper/records":
		q := r.URL.Query()
		revision, _ := strconv.ParseUint(q.Get("revision"), 10, 64)
		page, err := s.runtime.mapper.QueryRecords(MapperRecordQuery{Search: q.Get("q"), State: q.Get("state"), JobID: q.Get("job"), DeviceID: q.Get("device"), Type: q.Get("type"), Sort: q.Get("sort"), Repeated: q.Get("repeated") == "1", Offset: intQuery(r, "offset", 0), Limit: intQuery(r, "limit", 100), Revision: revision})
		if err != nil {
			writeError(w, 409, err.Error())
		} else {
			writeJSON(w, 200, page)
		}
	case r.Method == "GET" && path == "/api/mapper":
		writeJSON(w, 200, s.runtime.MapperStatus(r.URL.Query().Get("summary") != "1"))
	case r.Method == "GET" && path == "/api/v2/coverage":
		q := r.URL.Query()
		frequency, frequencyErr := strconv.ParseFloat(q.Get("frequencyHz"), 64)
		bandwidth, bandwidthErr := strconv.ParseFloat(q.Get("minimumBandwidthHz"), 64)
		if q.Get("minimumBandwidthHz") == "" {
			bandwidth, bandwidthErr = 1, nil
		}
		start, startErr := time.Parse(time.RFC3339Nano, q.Get("start"))
		end, endErr := time.Parse(time.RFC3339Nano, q.Get("end"))
		jobID := strings.TrimSpace(q.Get("job"))
		if jobID == "" || frequencyErr != nil || !isFinitePositive(frequency) || bandwidthErr != nil ||
			!isFinitePositive(bandwidth) || startErr != nil || endErr != nil || !end.After(start) || end.Sub(start) > 2*time.Hour {
			writeError(w, http.StatusBadRequest, "Supply a Mapper job, frequencyHz and an RFC 3339 start and end within two hours.")
			return
		}
		report, err := s.runtime.MapperChannelCoverage(jobID, frequency, bandwidth, start.UTC(), end.UTC())
		switch {
		case errors.Is(err, ErrNotFound):
			writeError(w, http.StatusNotFound, "Mapper job not found")
		case err != nil:
			writeError(w, http.StatusServiceUnavailable, err.Error())
		default:
			writeJSON(w, http.StatusOK, report)
		}
	case r.Method == "POST" && path == "/api/mapper/plans/preview":
		var job MapperJob
		if !decodeBody(w, r, &job) {
			return
		}
		preview, err := s.runtime.previewNativeMapperPlan(job)
		writeResult(w, preview, err, http.StatusOK)
	case r.Method == "GET" && path == "/api/mapper/progress":
		writeJSON(w, 200, s.runtime.MapperProgress())
	case r.Method == "GET" && path == "/api/mapper/jobs":
		writeJSON(w, 200, s.runtime.MapperJobs())
	case r.Method == "GET" && path == "/api/mapper/jobs/export":
		job, ok := s.runtime.MapperJob(strings.TrimSpace(r.URL.Query().Get("id")))
		if !ok {
			writeError(w, http.StatusNotFound, "Mapper job not found")
			return
		}
		job.ID = ""
		job.NativeIntent = nil
		job.State = "idle"
		job.Progress = MapperProgress{}
		job.LastError = ""
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Mapper-Job.json")
		writeJSON(w, 200, job)
	case r.Method == "POST" && path == "/api/mapper/jobs":
		var job MapperJob
		if !decodeBody(w, r, &job) {
			return
		}
		result, err := s.runtime.SaveMapperJob(job)
		writeResult(w, result, err, http.StatusCreated)
	case r.Method == "DELETE" && path == "/api/mapper/jobs":
		err := s.runtime.DeleteMapperJob(strings.TrimSpace(r.URL.Query().Get("id")))
		writeResult(w, s.runtime.MapperStatus(), err, 200)
	case r.Method == "POST" && path == "/api/mapper/jobs/start":
		var body struct {
			ID string `json:"id"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		result, err := s.runtime.StartMapperJob(body.ID)
		writeResult(w, result, err, 200)
	case r.Method == "POST" && path == "/api/mapper/jobs/start-all":
		var job MapperJob
		if !decodeBody(w, r, &job) {
			return
		}
		result, err := s.runtime.StartMapperJobsAll(job)
		writeResult(w, result, err, 200)
	case r.Method == "POST" && path == "/api/mapper/jobs/preview":
		var job MapperJob
		if !decodeBody(w, r, &job) {
			return
		}
		writeJSON(w, http.StatusOK, s.runtime.MapperJobPreview(job.Config))
	case r.Method == "POST" && path == "/api/mapper/jobs/stop":
		var body struct {
			ID string `json:"id"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		writeJSON(w, 200, s.runtime.StopMapperJob(body.ID))
	case r.Method == "POST" && path == "/api/mapper/jobs/stop-all":
		writeJSON(w, 200, s.runtime.StopAllMapperJobs())
	case r.Method == "PUT" && path == "/api/mapper":
		var config MapperConfig
		if !decodeBody(w, r, &config) {
			return
		}
		result, err := s.runtime.UpdateMapper(config)
		writeResult(w, result, err, 200)
	case r.Method == "POST" && path == "/api/mapper/upload":
		writeJSON(w, 200, s.runtime.UploadMapperNow())
	case r.Method == "POST" && path == "/api/mapper/upload-one":
		var body struct {
			FrequencyHz float64 `json:"frequencyHz"`
			RecordID    string  `json:"recordID"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		writeJSON(w, 200, s.runtime.UploadMapperFrequency(body.FrequencyHz, body.RecordID))
	case r.Method == "POST" && path == "/api/mapper/clear":
		writeJSON(w, 200, s.runtime.ClearMapperRecords())
	case r.Method == "POST" && path == "/api/mapper/confirm":
		var body struct {
			FrequencyHz float64 `json:"frequencyHz"`
			RecordID    string  `json:"recordID"`
			Modulation  string  `json:"modulation"`
			Protocol    string  `json:"protocol"`
			Notes       string  `json:"notes"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		result, err := s.runtime.ConfirmMapperLearning(body.FrequencyHz, body.Modulation, body.Protocol, body.Notes, body.RecordID)
		writeResult(w, result, err, 200)
	case r.Method == "GET" && path == "/api/mapper/export.csv":
		data, _, err := s.runtime.MapperCSV()
		if err != nil {
			writeError(w, 500, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Mapper.csv")
		_, _ = w.Write(data)
	case r.Method == "GET" && path == "/api/mapper/chirp-preview":
		writeJSON(w, 200, s.runtime.mapper.CHIRPPreview())
	case r.Method == "GET" && path == "/api/mapper/export-chirp.csv":
		data, rows, err := s.runtime.MapperCHIRPCSV()
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		if rows == 0 {
			writeError(w, 400, "No verified analog memories are representable. Review the CHIRP export exclusions.")
			return
		}
		w.Header().Set("X-GP-SDR-Exported", strconv.Itoa(rows))
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-verified-channels.chirp.csv")
		_, _ = w.Write(data)
	case r.Method == "GET" && path == "/api/mapper/apps-script.gs":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Additions-Queue.gs")
		_, _ = io.WriteString(w, mapperAppsScript)
	case r.Method == "POST" && path == "/api/mapper/save":
		if !requestIsLocal(r) {
			writeError(w, http.StatusForbidden, "Mapper files can only be saved from the GP-SDR computer. Use Download CSV from a remote browser.")
			return
		}
		result, err := s.runtime.SaveMapperCSV()
		writeResult(w, result, err, 200)
	case r.Method == "GET" && path == "/api/profiles":
		writeJSON(w, 200, s.runtime.Profiles.All())
	case r.Method == "POST" && path == "/api/profiles":
		var profile ScanProfile
		if !decodeBody(w, r, &profile) {
			return
		}
		saved, err := s.runtime.Profiles.Save(profile)
		writeResult(w, saved, err, 201)
	case r.Method == "POST" && path == "/api/profiles/import":
		data, err := io.ReadAll(io.LimitReader(r.Body, 1_000_001))
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		saved, err := s.runtime.Profiles.Import(data)
		writeResult(w, saved, err, 201)
	case r.Method == "POST" && path == "/api/profiles/import-channels":
		data, err := io.ReadAll(io.LimitReader(r.Body, 5_000_001))
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		saved, err := s.runtime.Profiles.ImportChannelCSV(r.URL.Query().Get("filename"), data)
		writeResult(w, saved, err, 201)
	case r.Method == "POST" && path == "/api/profiles/import-database":
		data, err := io.ReadAll(io.LimitReader(r.Body, 5_000_001))
		if err != nil {
			writeError(w, 400, err.Error())
			return
		}
		saved, err := s.runtime.Profiles.ImportChannelDatabase(r.URL.Query().Get("filename"), data)
		writeResult(w, map[string]any{"profiles": saved, "profileCount": len(saved)}, err, 201)
	case r.Method == "POST" && path == "/api/profiles/duplicate":
		saved, err := s.runtime.Profiles.Duplicate(r.URL.Query().Get("id"))
		writeResult(w, saved, err, 201)
	case r.Method == "DELETE" && path == "/api/profiles":
		err := s.runtime.Profiles.Delete(r.URL.Query().Get("id"))
		if err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, map[string]any{"ok": true, "message": "Profile deleted."})
		}
	case r.Method == "GET" && path == "/api/profiles/export":
		data, err := s.runtime.Profiles.Export(r.URL.Query().Get("id"))
		if err != nil {
			writeError(w, 404, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/vnd.gp-sdr.profile+json")
		w.Header().Set("Content-Disposition", "attachment; filename=GP-SDR-Profile.json")
		_, _ = w.Write(data)
	case r.Method == "GET" && path == "/api/mapper/clip":
		q := r.URL.Query()
		hz, err := strconv.ParseFloat(q.Get("frequencyHz"), 64)
		if err != nil || !isFinitePositive(hz) {
			writeError(w, 400, "Invalid frequency")
			return
		}
		id := s.runtime.Events.latestMapperClip(hz, q.Get("record"), q.Get("job"))
		writeJSON(w, 200, map[string]string{"id": id})
	case r.Method == "GET" && path == "/api/events":
		query := strings.TrimSpace(r.URL.Query().Get("q"))
		if query != "" {
			writeJSON(w, 200, s.runtime.Events.Search(query, intQuery(r, "limit", 200)))
		} else {
			writeJSON(w, 200, s.runtime.Events.Recent(intQuery(r, "limit", 200)))
		}
	case r.Method == "GET" && path == "/api/images":
		s.serveEventImage(w, r)
	case r.Method == "GET" && path == "/api/audio":
		s.serveEventAudio(w, r)
	case r.Method == "GET" && path == "/api/live-audio":
		s.serveLiveAudio(w, r)
	case r.Method == "GET" && path == "/api/signals":
		writeJSON(w, 200, s.runtime.Events.Signals(intQuery(r, "limit", 500)))
	case r.Method == "POST" && path == "/api/control/start":
		var body struct {
			ProfileID string                `json:"profileID"`
			DeviceID  string                `json:"deviceID,omitempty"`
			Controls  *BandReceiverSettings `json:"controls,omitempty"`
		}
		if !decodeBody(w, r, &body) {
			return
		}
		if err := s.runtime.StartOnDevice(body.ProfileID, body.DeviceID, body.Controls); err != nil {
			writeError(w, 400, err.Error())
		} else {
			writeJSON(w, 200, s.runtime.Status())
		}
	case r.Method == "POST" && path == "/api/control/stop":
		s.runtime.Stop()
		writeJSON(w, 200, s.runtime.Status())
	case r.Method == "GET" && path == "/api/mixer":
		writeJSON(w, 200, s.runtime.Mixer())
	case r.Method == "POST" && path == "/api/mixer":
		var body struct {
			ID          string `json:"id"`
			Muted, Solo *bool
			Volume, Pan *float64
		}
		if !decodeBody(w, r, &body) {
			return
		}
		item, err := s.runtime.UpdateMixer(body.ID, body.Muted, body.Solo, body.Volume, body.Pan)
		writeResult(w, item, err, 200)
	case r.Method == "GET" && path == "/api/receiver-plan":
		writeJSON(w, 200, s.runtime.Plan())
	default:
		writeError(w, 404, "Not found.")
	}
}

func (s *Server) handlePasswordLogin(w http.ResponseWriter, r *http.Request) {
	if s.password == nil {
		writeError(w, http.StatusNotFound, "Password sign-in has not been configured on this receiver.")
		return
	}
	if !s.secureRequest(r) {
		writeError(w, http.StatusForbidden, "Password sign-in requires HTTPS.")
		return
	}
	defer r.Body.Close()
	var request struct {
		Password string `json:"password"`
	}
	if !decodeBody(w, r, &request) {
		return
	}
	if !s.password.validPassword(request.Password) {
		writeError(w, http.StatusUnauthorized, "Password was not accepted.")
		return
	}
	if err := s.password.issueSession(w); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create a sign-in session.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return s.trustProxyHeaders && s.trustedProxy(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func requestIsLocal(r *http.Request) bool {
	local, _ := r.Context().Value(localAccessContextKey{}).(bool)
	return local
}

func (s *Server) serveLiveAudio(w http.ResponseWriter, r *http.Request) {
	if s.runtime.audioHub == nil {
		writeError(w, 503, "Live audio is unavailable.")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "Streaming is unavailable.")
		return
	}
	frames, unsubscribe := s.runtime.audioHub.Subscribe()
	defer unsubscribe()
	w.Header().Set("Content-Type", "application/vnd.gp-sdr.pcm")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case frame, open := <-frames:
			if !open {
				return
			}
			identifier := []byte(s.runtime.liveAudioIdentifier(frame))
			if len(identifier) == 0 {
				continue
			}
			if len(identifier) > 65535 || len(frame.Samples) > 10_000_000 {
				continue
			}
			var packet bytes.Buffer
			packet.Grow(10 + len(identifier) + len(frame.Samples)*2)
			_ = binary.Write(&packet, binary.LittleEndian, uint16(len(identifier)))
			_ = binary.Write(&packet, binary.LittleEndian, uint32(frame.SampleRate))
			_ = binary.Write(&packet, binary.LittleEndian, uint32(len(frame.Samples)))
			_, _ = packet.Write(identifier)
			_ = binary.Write(&packet, binary.LittleEndian, frame.Samples)
			if _, err := w.Write(packet.Bytes()); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) serveEventAudio(w http.ResponseWriter, r *http.Request) {
	event, ok := s.runtime.Events.Get(r.URL.Query().Get("id"))
	extension := ""
	if event.AudioPath != nil {
		extension = strings.ToLower(filepath.Ext(*event.AudioPath))
	}
	if !ok || event.AudioPath == nil || (extension != ".wav" && extension != ".mp3") {
		writeError(w, 404, "Recording not found.")
		return
	}
	recordingRoot := filepath.Join(s.runtime.dataDirectory, "Recordings")
	relative, err := filepath.Rel(recordingRoot, *event.AudioPath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		writeError(w, 403, "Recording path is outside GP-SDR storage.")
		return
	}
	file, err := os.Open(*event.AudioPath)
	if err != nil {
		writeError(w, 404, "Recording not found.")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeError(w, 404, "Recording not found.")
		return
	}
	if extension == ".mp3" {
		w.Header().Set("Content-Type", "audio/mpeg")
	} else {
		w.Header().Set("Content-Type", "audio/wav")
	}
	http.ServeContent(w, r, filepath.Base(*event.AudioPath), info.ModTime(), file)
}

func decodeBody(w http.ResponseWriter, r *http.Request, value any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		writeError(w, 400, "Invalid request: "+err.Error())
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeError(w, 400, "Request must contain one complete JSON value.")
		return false
	}
	return true
}
func writeResult(w http.ResponseWriter, value any, err error, status int) {
	if err != nil {
		var channelError *ChannelImportError
		if errors.As(err, &channelError) {
			writeJSON(w, 400, map[string]any{"ok": false, "message": err.Error(), "importReport": channelError.Report})
			return
		}
		writeError(w, 400, err.Error())
		return
	}
	writeJSON(w, status, value)
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		log.Printf("encode response: %v", err)
	}
}
func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"ok": false, "message": message})
}
func intQuery(r *http.Request, key string, fallback int) int {
	value := strings.TrimSpace(r.URL.Query().Get(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fallback
	}
	return parsed
}
