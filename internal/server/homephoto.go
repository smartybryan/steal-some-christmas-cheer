package server

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"

	"github.com/smartybryan/steal-some-christmas-cheer/internal/imaging"
	"github.com/smartybryan/steal-some-christmas-cheer/internal/store"
)

// The Duck HQ photo is uploaded by the owner and shown at the start of the
// public trail.

func (s *Server) homePhotoURL(ctx context.Context, duck string) string {
	version, ok, err := s.store.ImageVersion(ctx, store.HomePhotoName(duck))
	if err != nil {
		log.Printf("home photo version: %v", err)
	}
	if !ok {
		return ""
	}
	q := url.Values{"v": {strconv.FormatInt(version, 36)}}
	if duck != store.OwnerDuck {
		q.Set("id", duck)
	}
	return s.cfg.PublicURL + "/api/home-photo?" + q.Encode()
}

func (s *Server) handleHomePhoto(w http.ResponseWriter, r *http.Request) {
	duck := r.URL.Query().Get("id")
	if duck != store.OwnerDuck && !validDuckID(duck) {
		http.NotFound(w, r)
		return
	}
	photo, err := s.store.Image(r.Context(), store.HomePhotoName(duck))
	// The URL changes whenever the photo does, so it can be cached for a long time.
	writePhoto(w, photo, err, "public, max-age=86400")
}

func (s *Server) handlePutHomePhoto(w http.ResponseWriter, r *http.Request, duck string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "That upload was too big or garbled. Try a smaller photo.")
		return
	}
	defer r.MultipartForm.RemoveAll()
	photo, ok := readPhoto(w, r, "Please choose a photo to upload.")
	if !ok {
		return
	}
	if err := s.store.SaveImage(r.Context(), store.HomePhotoName(duck), photo, s.cfg.Now()); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"homePhotoUrl": s.homePhotoURL(r.Context(), duck)})
}

func (s *Server) handleDeleteHomePhoto(w http.ResponseWriter, r *http.Request, duck string) {
	if err := s.store.DeleteImage(r.Context(), store.HomePhotoName(duck)); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"homePhotoUrl": ""})
}

// readPhoto reads the "photo" file from a parsed multipart form and
// normalizes it. On failure it writes an error response and returns false.
func readPhoto(w http.ResponseWriter, r *http.Request, missingMsg string) ([]byte, bool) {
	file, _, err := r.FormFile("photo")
	if err != nil {
		writeError(w, http.StatusBadRequest, missingMsg)
		return nil, false
	}
	defer file.Close()
	raw, err := io.ReadAll(file)
	if err != nil {
		writeError(w, http.StatusBadRequest, "We couldn't read that photo.")
		return nil, false
	}
	photo, err := imaging.Normalize(raw, maxPhotoSide)
	if errors.Is(err, imaging.ErrTooLarge) {
		writeError(w, http.StatusBadRequest, "That photo is enormous! Please use a smaller one.")
		return nil, false
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "We couldn't read that photo. Please use a JPEG, PNG, GIF, or WebP image.")
		return nil, false
	}
	return photo, true
}
