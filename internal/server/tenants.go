package server

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/smartybryan/steal-some-christmas-cheer/internal/auth"
	"github.com/smartybryan/steal-some-christmas-cheer/internal/store"
)

// Other people can track their own ducks on this site, but only with an
// invite from the site admin. Each invite link works once. The admin can see
// every duck and delete any of them.

const minPasswordLength = 8

var idEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// randomID returns n random bytes as lowercase base32 (letters and digits 2-7).
func randomID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails
	return strings.ToLower(idEncoding.EncodeToString(b))
}

func newDuckID() string     { return randomID(5) }  // 8 characters; public, printed on signs
func newInviteCode() string { return randomID(15) } // 24 characters; secret

func (s *Server) inviteURL(code string) string {
	return strings.TrimSuffix(s.cfg.SiteURL, "/") + "/join.html?invite=" + code
}

func (s *Server) handleCheckInvite(w http.ResponseWriter, r *http.Request) {
	open, err := s.store.InviteIsOpen(r.Context(), r.PathValue("code"), s.cfg.Now())
	if err != nil {
		serverError(w, err)
		return
	}
	if !open {
		writeError(w, http.StatusNotFound, errInviteMessage)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

const errInviteMessage = "That invite link has already been used or has expired. Ask for a new one!"

type joinRequest struct {
	Invite      string `json:"invite"`
	Password    string `json:"password"`
	OwnerName   string `json:"ownerName"`
	NotifyEmail string `json:"notifyEmail"`
}

func (s *Server) handleJoin(w http.ResponseWriter, r *http.Request) {
	if !s.joinRL.allow(s.clientIP(r), s.cfg.Now()) {
		writeError(w, http.StatusTooManyRequests, "Too many attempts. Try again later.")
		return
	}
	var req joinRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request.")
		return
	}
	settings, msg := sanitizeSettings(store.Settings{OwnerName: req.OwnerName, NotifyEmail: req.NotifyEmail})
	switch {
	case msg != "":
	case settings.OwnerName == "":
		msg = "Please enter your name, like “The Smith Family”."
	case utf8.RuneCountInString(req.Password) < minPasswordLength:
		msg = "Please choose a password with at least 8 characters."
	case len(req.Password) > 200:
		msg = "That password is a bit long."
	}
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}

	// Check the invite before the (deliberately slow) password hash.
	open, err := s.store.InviteIsOpen(r.Context(), req.Invite, s.cfg.Now())
	if err != nil {
		serverError(w, err)
		return
	}
	if !open {
		writeError(w, http.StatusBadRequest, errInviteMessage)
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		serverError(w, err)
		return
	}
	duck := store.Duck{ID: newDuckID(), CreatedAt: s.cfg.Now().UTC(), PasswordHash: hash}
	err = s.store.CreateDuck(r.Context(), req.Invite, duck, settings)
	if errors.Is(err, store.ErrInviteInvalid) {
		writeError(w, http.StatusBadRequest, errInviteMessage)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	log.Printf("new duck %s created for %q", duck.ID, settings.OwnerName)
	writeJSON(w, http.StatusCreated, map[string]any{
		"duckId": duck.ID,
		"token":  s.cfg.Signer.SessionToken(duck.ID, s.cfg.Now(), ownerTokenTTL),
	})
}

// ---------- admin ----------

type adminDuck struct {
	store.DuckSummary
	TrailURL string `json:"trailUrl"`
	SignURL  string `json:"signUrl"`
}

func (s *Server) handleListDucks(w http.ResponseWriter, r *http.Request) {
	ducks, err := s.store.Ducks(r.Context())
	if err != nil {
		serverError(w, err)
		return
	}
	out := make([]adminDuck, 0, len(ducks))
	for _, d := range ducks {
		out = append(out, adminDuck{DuckSummary: d, TrailURL: s.siteLink("index.html", d.ID), SignURL: s.siteLink("sign.html", d.ID)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"ducks": out})
}

func (s *Server) handleDeleteDuck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("duck")
	if !validDuckID(id) {
		writeError(w, http.StatusNotFound, "That duck no longer exists.")
		return
	}
	err := s.store.DeleteDuck(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "That duck no longer exists.")
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	log.Printf("duck %s deleted by the admin", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type adminInvite struct {
	store.Invite
	URL string `json:"url"`
}

func (s *Server) handleListInvites(w http.ResponseWriter, r *http.Request) {
	invites, err := s.store.OpenInvites(r.Context(), s.cfg.Now())
	if err != nil {
		serverError(w, err)
		return
	}
	out := make([]adminInvite, 0, len(invites))
	for _, inv := range invites {
		out = append(out, adminInvite{Invite: inv, URL: s.inviteURL(inv.Code)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"invites": out})
}

func (s *Server) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Note string `json:"note"` // who it's for, so the admin remembers
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "Bad request.")
		return
	}
	now := s.cfg.Now().UTC()
	inv := store.Invite{Code: newInviteCode(), Note: truncate(clean(body.Note), 120), CreatedAt: now, ExpiresAt: now.Add(inviteTTL)}
	if err := s.store.CreateInvite(r.Context(), inv); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, adminInvite{Invite: inv, URL: s.inviteURL(inv.Code)})
}

func (s *Server) handleDeleteInvite(w http.ResponseWriter, r *http.Request) {
	err := s.store.DeleteInvite(r.Context(), r.PathValue("code"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "That invite was already used or removed.")
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
