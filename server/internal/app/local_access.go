package app

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const localSessionCookie = "gp_sdr_local_session"

type localAccessContextKey struct{}

// Keep local credentials on the user's OS configuration filesystem, never in
// the removable recordings volume. Requested modes are checked after chmod.
func protectedSecurityDirectory() (string, error) {
	directory := os.Getenv("GPSDR_SECURITY_DIR")
	if directory == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		directory = filepath.Join(base, "GP-SDR", "Security")
	}
	directory, err := filepath.Abs(directory)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", errors.New("security directory must be a real private directory")
	}
	if err = os.Chmod(directory, 0700); err != nil {
		return "", err
	}
	info, err = os.Stat(directory)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return "", errors.New("security filesystem cannot enforce private directory permissions")
	}
	resolved, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return "", err
	}
	if err := checkCredentialFilesystem(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

func LoadLocalAccess(dataDirectory string, port int) (string, error) {
	directory, err := protectedSecurityDirectory()
	if err != nil {
		return "", err
	}
	dataRoot, err := filepath.Abs(dataDirectory)
	if err != nil {
		return "", err
	}
	// macOS /var and removable-volume mount aliases can name the same directory.
	// Compare resolved paths so an alias cannot put secrets inside recordings.
	dataRoot, err = filepath.EvalSymlinks(dataRoot)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(dataRoot, directory)
	if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", errors.New("local credentials must be outside the recordings data directory")
	}
	path := filepath.Join(directory, "local-token")
	token := strings.TrimSpace(os.Getenv("GPSDR_LOCAL_TOKEN"))
	if token == "" {
		data, readErr := readProtectedCredential(path)
		if readErr == nil {
			token = strings.TrimSpace(string(data))
		} else if errors.Is(readErr, os.ErrNotExist) {
			secret := make([]byte, 32)
			if _, err = rand.Read(secret); err != nil {
				return "", err
			}
			token = hex.EncodeToString(secret)
			if err = writeBytesAtomic(path, []byte(token+"\n")); err != nil {
				return "", err
			}
		} else {
			return "", readErr
		}
	}
	if len(token) < 32 {
		return "", errors.New("local access credential is invalid")
	}
	for _, display := range []string{"browser", "touch"} {
		name := "bootstrap.html"
		if display == "touch" {
			name = "bootstrap-kiosk.html"
		}
		document := `<!doctype html><meta charset="utf-8"><title>GP-SDR local sign-in</title><p>Opening GP-SDR…</p><form method="post" action="http://127.0.0.1:` + strconv.Itoa(port) + `/api/auth/local"><input type="hidden" name="credential" value="` + html.EscapeString(token) + `"><input type="hidden" name="display" value="` + display + `"><button>Open GP-SDR</button></form><script>document.forms[0].submit()</script>`
		if err = writeBytesAtomic(filepath.Join(directory, name), []byte(document)); err != nil {
			return "", err
		}
	}
	return token, nil
}

func readProtectedCredential(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("credential file must be a private regular file")
	}
	return os.ReadFile(path)
}

func LocalBootstrapURL() (string, error) {
	directory, err := protectedSecurityDirectory()
	if err != nil {
		return "", err
	}
	return (&url.URL{Scheme: "file", Path: filepath.Join(directory, "bootstrap.html")}).String(), nil
}

func (s *Server) SetLocalAuthentication(token string) { s.localToken = token }

func localRequestHost(r *http.Request) bool {
	host := r.Host
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
func hasProxyMetadata(r *http.Request) bool {
	for key := range r.Header {
		if strings.EqualFold(key, "Forwarded") || strings.HasPrefix(strings.ToLower(key), "x-forwarded-") || strings.EqualFold(key, "X-Real-IP") {
			return true
		}
	}
	return false
}
func (s *Server) localSessionValue() string {
	mac := hmac.New(sha256.New, []byte(s.localToken))
	mac.Write([]byte("GP-SDR local session v1"))
	return hex.EncodeToString(mac.Sum(nil))
}
func (s *Server) localAuthorized(r *http.Request) bool {
	if s.localToken == "" || !isLoopbackRequest(r) || !localRequestHost(r) || hasProxyMetadata(r) {
		return false
	}
	if provided := r.Header.Get("X-GP-SDR-Local-Token"); provided != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.localToken)) == 1 {
		return true
	}
	cookie, err := r.Cookie(localSessionCookie)
	return err == nil && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(s.localSessionValue())) == 1
}
func (s *Server) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	if s.localToken == "" || !isLoopbackRequest(r) || !localRequestHost(r) || hasProxyMetadata(r) {
		writeError(w, 403, "Local sign-in is available only on this computer.")
		return
	}
	// A protected file form has Origin null. This narrow exception still needs
	// the explicit credential and never authorizes other foreign-origin writes.
	origin := r.Header.Get("Origin")
	if origin != "null" && origin != "" && !s.sameOrigin(r, origin) {
		writeError(w, 403, "Local sign-in origin was rejected.")
		return
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, 400, "Invalid local sign-in request.")
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("credential")), []byte(s.localToken)) != 1 {
		writeError(w, 401, "Local credential was not accepted.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: localSessionCookie, Value: s.localSessionValue(), Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	display := "browser"
	if r.PostForm.Get("display") == "touch" {
		display = "touch"
	}
	http.Redirect(w, r, "/?display="+display+"#field-collection", http.StatusSeeOther)
}
func (s *Server) sameOrigin(r *http.Request, origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return false
	}
	scheme := "http"
	if s.secureRequest(r) {
		scheme = "https"
	}
	return parsed.Scheme == scheme && strings.EqualFold(parsed.Host, r.Host)
}

func (s *Server) validateRequestBoundary(w http.ResponseWriter, r *http.Request) bool {
	host := r.Host
	if strings.ContainsAny(host, "/\\@ \t\r\n") || host == "" {
		writeError(w, 400, "Invalid request host.")
		return false
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" && !s.sameOrigin(r, origin) {
		writeError(w, 403, "Cross-origin changes are not allowed.")
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" {
		writeError(w, 403, "Cross-site changes are not allowed.")
		return false
	}
	return true
}

func (s *Server) configureTrustedProxies(value string) error {
	networks := []*net.IPNet{}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			if ip.To4() != nil {
				entry += "/32"
			} else {
				entry += "/128"
			}
		}
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			return fmt.Errorf("invalid trusted proxy address %q", entry)
		}
		networks = append(networks, network)
	}
	s.trustedProxies = networks
	return nil
}
func (s *Server) trustedProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	for _, network := range s.trustedProxies {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
