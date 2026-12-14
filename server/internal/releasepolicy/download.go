package releasepolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const LatestReleaseURL = "https://api.github.com/repos/DragonKeeperAlex/GP-SDR/releases/latest"
const metadataLimit int64 = 1 << 20

type DownloadCandidate struct {
	Candidate
	ManifestURL string `json:"manifestURL"`
	ArchiveURL  string `json:"archiveURL"`
	ReleaseURL  string `json:"releaseURL"`
}

func secureURL(raw string) error {
	u, e := url.Parse(raw)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("update transport requires an HTTPS URL without credentials or fragment")
	}
	return nil
}

// A private client copy keeps tests' TLS roots but cannot inherit an unsafe
// redirect policy, unbounded timeout or automatic decompression expansion.
func downloadClient(base *http.Client) *http.Client {
	c := http.Client{Timeout: 10 * time.Minute}
	if base != nil {
		c.Transport = base.Transport
	}
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many update redirects")
		}
		return secureURL(req.URL.String())
	}
	return &c
}

func response(client *http.Client, raw string) (*http.Response, error) {
	if e := secureURL(raw); e != nil {
		return nil, e
	}
	req, e := http.NewRequest(http.MethodGet, raw, nil)
	if e != nil {
		return nil, e
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Accept", "application/vnd.github+json")
	r, e := downloadClient(client).Do(req)
	if e != nil {
		return nil, e
	}
	if r.StatusCode != http.StatusOK || secureURL(r.Request.URL.String()) != nil || (r.Header.Get("Content-Encoding") != "" && r.Header.Get("Content-Encoding") != "identity") {
		r.Body.Close()
		return nil, errors.New("update download response rejected")
	}
	return r, nil
}

func fetchMetadata(client *http.Client, raw string) ([]byte, error) {
	r, e := response(client, raw)
	if e != nil {
		return nil, e
	}
	defer r.Body.Close()
	if r.ContentLength > metadataLimit {
		return nil, errors.New("update metadata exceeds limit")
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, metadataLimit+1))
	if int64(len(b)) > metadataLimit {
		return nil, errors.New("update metadata exceeds limit")
	}
	return b, e
}

// CheckRelease treats transport metadata only as a locator. Availability is
// returned only after authenticating the independent publisher's signed bytes.
func CheckRelease(client *http.Client, feed string, p Policy) (DownloadCandidate, error) {
	var out DownloadCandidate
	b, e := fetchMetadata(client, feed)
	if e != nil {
		return out, e
	}
	var release struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if e = json.Unmarshal(b, &release); e != nil {
		return out, e
	}
	version := strings.TrimPrefix(release.Tag, "v")
	if len(version) > 128 {
		return out, errors.New("release version too long")
	}
	if _, e = parseVersion(version); e != nil {
		return out, e
	}
	p.Expected = version
	p.Artifact = "GP-SDR-" + version + "-macos-universal.zip"
	for _, a := range release.Assets {
		switch a.Name {
		case "release-manifest.json":
			if out.ManifestURL != "" {
				return out, errors.New("duplicate manifest asset")
			}
			out.ManifestURL = a.URL
		case p.Artifact:
			if out.ArchiveURL != "" {
				return out, errors.New("duplicate package asset")
			}
			out.ArchiveURL = a.URL
		}
	}
	if e = secureURL(out.ArchiveURL); e != nil {
		return out, e
	}
	b, e = fetchMetadata(client, out.ManifestURL)
	if e != nil {
		return out, e
	}
	out.Candidate, e = Authenticate(b, p)
	if e != nil {
		return out, e
	}
	out.ReleaseURL = "https://github.com/DragonKeeperAlex/GP-SDR/releases/tag/v" + url.PathEscape(version)
	return out, nil
}

// DownloadRelease authenticates the fresh manifest BEFORE opening the package
// connection. The signed size caps bytes written even for chunked responses.
func DownloadRelease(client *http.Client, manifestURL, archiveURL, directory string, p Policy) (Candidate, error) {
	var c Candidate
	if e := secureURL(archiveURL); e != nil {
		return c, e
	}
	b, e := fetchMetadata(client, manifestURL)
	if e != nil {
		return c, e
	}
	c, e = Authenticate(b, p)
	if e != nil {
		return c, e
	}
	manifestPath := filepath.Join(directory, "release-manifest.json")
	archivePath := filepath.Join(directory, "package.zip")
	f, e := os.OpenFile(manifestPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return c, e
	}
	_, e = f.Write(b)
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		os.Remove(manifestPath)
		return c, e
	}
	complete := false
	archiveOwned := false
	defer func() {
		if !complete {
			os.Remove(manifestPath)
			if archiveOwned {
				os.Remove(archivePath)
			}
		}
	}()
	r, e := response(client, archiveURL)
	if e != nil {
		return c, e
	}
	defer r.Body.Close()
	if r.ContentLength > c.Artifact.Size {
		return c, errors.New("package exceeds signed size")
	}
	f, e = os.OpenFile(archivePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return c, e
	}
	archiveOwned = true
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(f, h), io.LimitReader(r.Body, c.Artifact.Size))
	if e == nil && n == c.Artifact.Size {
		var extra [1]byte
		count, re := r.Body.Read(extra[:])
		if count != 0 || re != io.EOF {
			e = errors.New("package exceeds signed size or did not finish")
		}
	}
	if e == nil && (n != c.Artifact.Size || hex.EncodeToString(h.Sum(nil)) != c.Artifact.SHA256) {
		e = errors.New("package size or hash does not match signed manifest")
	}
	if e == nil {
		e = f.Sync()
	}
	ce = f.Close()
	if e == nil {
		e = ce
	}
	if e != nil {
		return c, fmt.Errorf("authenticated package rejected: %w", e)
	}
	complete = true
	return c, nil
}
