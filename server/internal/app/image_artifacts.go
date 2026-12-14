package app

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func checkedPNG(data []byte) error {
	if len(data) > 32<<20 {
		return errors.New("image exceeds 32 MiB limit")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 16_000_000 {
		return errors.New("image dimensions exceed the review limit")
	}
	_, err = png.Decode(bytes.NewReader(data))
	return err
}
func (s *EventStore) persistDecoderArtifacts(eventID string, messages []DecoderMessage) ([]DecoderMessage, error) {
	result := append([]DecoderMessage(nil), messages...)
	root := filepath.Join(filepath.Dir(filepath.Dir(s.path)), "Images")
	for i, message := range result {
		if message.ArtifactPath == "" {
			continue
		}
		if message.ArtifactType != "image/png" {
			return nil, errors.New("unsupported decoder artifact type")
		}
		real, err := filepath.EvalSymlinks(message.ArtifactPath)
		if err != nil {
			return nil, err
		}
		absoluteRoot, _ := filepath.Abs(root)
		rel, err := filepath.Rel(absoluteRoot, real)
		stored := err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		tempRoot, _ := filepath.EvalSymlinks(os.TempDir())
		if !stored && (filepath.Dir(real) != tempRoot || !strings.HasPrefix(filepath.Base(real), "gpsdr-decoded-") || filepath.Ext(real) != ".png") {
			return nil, errors.New("decoder artifact path is outside owned temporary/image storage")
		}
		info, err := os.Stat(real)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() || info.Size() > 32<<20 {
			return nil, errors.New("invalid or oversized image artifact")
		}
		data, err := os.ReadFile(real)
		if err != nil {
			return nil, err
		}
		if err = checkedPNG(data); err != nil {
			return nil, fmt.Errorf("invalid decoded PNG: %w", err)
		}
		key, content := sha256.Sum256([]byte(eventID)), sha256.Sum256(data)
		dest := filepath.Join(root, fmt.Sprintf("%x", key), fmt.Sprintf("%x.png", content))
		if err = writeBytesAtomic(dest, data); err != nil {
			return nil, err
		}
		absolute, _ := filepath.Abs(dest)
		result[i].ArtifactPath = absolute
	}
	return result, nil
}
func (s *Server) serveEventImage(w http.ResponseWriter, r *http.Request) {
	event, ok := s.runtime.Events.Get(r.URL.Query().Get("id"))
	index := intQuery(r, "index", 0)
	if !ok || index < 0 || index >= len(event.DecoderMessages) {
		writeError(w, 404, "Image not found")
		return
	}
	message := event.DecoderMessages[index]
	root, err := filepath.EvalSymlinks(filepath.Join(s.runtime.dataDirectory, "Images"))
	if err != nil {
		writeError(w, 404, "Image unavailable")
		return
	}
	file, err := filepath.EvalSymlinks(message.ArtifactPath)
	rel, relErr := filepath.Rel(root, file)
	if err != nil || relErr != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || message.ArtifactType != "image/png" {
		writeError(w, 404, "Image unavailable")
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, file)
}
