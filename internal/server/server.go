// Package server exposes the duck-tracking HTTP API.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/smartybryan/steal-some-christmas-cheer/internal/auth"
	"github.com/smartybryan/steal-some-christmas-cheer/internal/notify"
	"github.com/smartybryan/steal-some-christmas-cheer/internal/store"
)

const (
	maxUploadBytes = 20 << 20
	maxPhotoSide   = 1600
	ownerTokenTTL  = 30 * 24 * time.Hour
	reviewLinkTTL  = 30 * 24 * time.Hour
	inviteTTL      = 30 * 24 * time.Hour
)

// Config controls the server's behavior.
type Config struct {
	OwnerPassword  string
	Signer         auth.Signer
	AllowedOrigins []string // origins (e.g. GitHub Pages) allowed to call the API
	PublicURL      string   // externally reachable base URL of this server
	SiteURL        string   // base URL of the website (may equal PublicURL)
	TrustProxy     bool     // use X-Forwarded-For for client IPs
	Static         fs.FS    // optional: serve the website from this server too
	Email          Mailer   // optional; nil when the server can't send email
	EmailFallback  string   // recipient when the owner hasn't set one in settings
	Now            func() time.Time
}

// Mailer sends an email to a specific recipient.
type Mailer interface {
	SendTo(ctx context.Context, to, subject, body string) error
}

// Server handles HTTP requests.
type Server struct {
	cfg        Config
	store      *store.Store
	notifier   notify.Notifier
	registerRL *rateLimiter
	loginRL    *rateLimiter
	joinRL     *rateLimiter
}

// New builds a Server.
func New(cfg Config, st *store.Store, n notify.Notifier) *Server {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Server{
		cfg:        cfg,
		store:      st,
		notifier:   n,
		registerRL: newRateLimiter(5, time.Hour),
		loginRL:    newRateLimiter(10, 15*time.Minute),
		joinRL:     newRateLimiter(10, time.Hour),
	}
}

// Handler returns the HTTP handler with all routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/public", s.handlePublic)
	mux.HandleFunc("GET /api/photos/{id}", s.handlePublicPhoto)
	mux.HandleFunc("POST /api/register", s.handleRegister)

	mux.HandleFunc("POST /api/owner/login", s.handleLogin)
	mux.HandleFunc("GET /api/owner/registrations", s.owner(s.handleListRegistrations))
	mux.HandleFunc("POST /api/owner/registrations/{id}", s.owner(s.handleReviewAPI))
	mux.HandleFunc("GET /api/owner/photos/{id}", s.owner(s.handleOwnerPhoto))
	mux.HandleFunc("GET /api/owner/settings", s.owner(s.handleGetSettings))
	mux.HandleFunc("PUT /api/owner/settings", s.owner(s.handlePutSettings))
	mux.HandleFunc("POST /api/owner/test-email", s.owner(s.handleTestEmail))
	mux.HandleFunc("PUT /api/owner/home-photo", s.owner(s.handlePutHomePhoto))
	mux.HandleFunc("DELETE /api/owner/home-photo", s.owner(s.handleDeleteHomePhoto))
	mux.HandleFunc("GET /api/home-photo", s.handleHomePhoto)

	mux.HandleFunc("GET /api/join/{code}", s.handleCheckInvite)
	mux.HandleFunc("POST /api/join", s.handleJoin)
	mux.HandleFunc("GET /api/admin/ducks", s.admin(s.handleListDucks))
	mux.HandleFunc("DELETE /api/admin/ducks/{duck}", s.admin(s.handleDeleteDuck))
	mux.HandleFunc("GET /api/admin/invites", s.admin(s.handleListInvites))
	mux.HandleFunc("POST /api/admin/invites", s.admin(s.handleCreateInvite))
	mux.HandleFunc("DELETE /api/admin/invites/{code}", s.admin(s.handleDeleteInvite))

	mux.HandleFunc("GET /review/{id}", s.handleReviewPage)
	mux.HandleFunc("GET /review/{id}/photo", s.handleReviewPhoto)
	mux.HandleFunc("POST /review/{id}", s.handleReviewSubmit)

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	if s.cfg.Static != nil {
		mux.Handle("GET /", http.FileServerFS(s.cfg.Static))
	}
	return s.cors(mux)
}

// ---------- public ----------

type publicStop struct {
	ID       int64     `json:"id"`
	Name     string    `json:"name"`
	Location string    `json:"location"`
	Message  string    `json:"message"`
	Date     time.Time `json:"date"`
	PhotoURL string    `json:"photoUrl,omitempty"`
}

func (s *Server) handlePublic(w http.ResponseWriter, r *http.Request) {
	duck, ok := s.duckParam(w, r, r.URL.Query().Get("id"))
	if !ok {
		return
	}
	settings, err := s.store.Settings(r.Context(), duck)
	if err != nil {
		serverError(w, err)
		return
	}
	trail, total, err := s.store.PublicTrail(r.Context(), duck, settings.RevealAll)
	if err != nil {
		serverError(w, err)
		return
	}
	stops := make([]publicStop, 0, len(trail))
	for _, reg := range trail {
		stop := publicStop{ID: reg.ID, Name: reg.Name, Location: reg.PublicLocation, Message: reg.Message, Date: reg.CreatedAt}
		if reg.Status == store.StatusApproved && reg.HasPhoto {
			stop.PhotoURL = s.cfg.PublicURL + "/api/photos/" + strconv.FormatInt(reg.ID, 10)
		}
		stops = append(stops, stop)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":     settings.Public(),
		"contact":      settings.Contact(),
		"homePhotoUrl": s.homePhotoURL(r.Context(), duck),
		"stops":        stops,
		"totalSteals":  total,
	})
}

func (s *Server) handlePublicPhoto(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	reg, err := s.store.Get(r.Context(), id)
	if err != nil {
		writePhoto(w, nil, err, "")
		return
	}
	settings, err := s.store.Settings(r.Context(), reg.DuckID)
	if err != nil {
		serverError(w, err)
		return
	}
	photo, err := s.store.PublicPhoto(r.Context(), reg.DuckID, id, settings.RevealAll)
	writePhoto(w, photo, err, "public, max-age=300")
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.registerRL.allow(s.clientIP(r), s.cfg.Now()) {
		writeError(w, http.StatusTooManyRequests, "Whoa there, speedy elf! Please try again later.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeError(w, http.StatusBadRequest, "That upload was too big or garbled. Try a smaller photo.")
		return
	}
	defer r.MultipartForm.RemoveAll()

	// Honeypot: real people never see or fill this field.
	if r.FormValue("website") != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}

	duck, ok := s.duckParam(w, r, r.FormValue("duck"))
	if !ok {
		return
	}
	reg := store.Registration{
		DuckID:    duck,
		CreatedAt: s.cfg.Now().UTC(),
		Name:      clean(r.FormValue("name")),
		Street:    clean(r.FormValue("street")),
		City:      clean(r.FormValue("city")),
		Message:   clean(r.FormValue("message")),
	}
	if msg := validate(reg); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	reg.PublicLocation = PublicLocation(reg.Street, reg.City)

	photo, ok := readPhoto(w, r, "Please include a photo of the duck in its new home!")
	if !ok {
		return
	}

	id, err := s.store.Create(r.Context(), reg, photo)
	if err != nil {
		serverError(w, err)
		return
	}
	go s.notifyOwner(id, reg)
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "id": id})
}

func (s *Server) notifyOwner(id int64, reg store.Registration) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	subject := "🦆 The duck has a new home! A photo needs vetting"
	body := fmt.Sprintf("%s registered the duck at %s, %s.\n\nApprove or reject: %s\n\nOwner page: %s",
		reg.Name, reg.Street, reg.City, s.reviewURL(id), s.siteLink("owner.html", reg.DuckID))
	if reg.DuckID == store.OwnerDuck {
		_ = s.notifier.Notify(ctx, subject, body) // the server's SMS/log notifiers belong to the admin
	} else {
		_ = notify.Log{}.Notify(ctx, subject+" (duck "+reg.DuckID+")", body)
	}
	if err := s.sendEmail(ctx, reg.DuckID, subject, body); err != nil && !errors.Is(err, errNoEmail) {
		log.Printf("notify email: %v", err)
	}
}

var errNoEmail = errors.New("email not configured")

// sendEmail emails a duck's owner at the address from their settings. The
// admin's duck falls back to the server's default recipient.
func (s *Server) sendEmail(ctx context.Context, duck, subject, body string) error {
	if s.cfg.Email == nil {
		return errNoEmail
	}
	settings, err := s.store.Settings(ctx, duck)
	if err != nil {
		return err
	}
	to := settings.NotifyEmail
	if duck == store.OwnerDuck {
		to = orDefault(to, s.cfg.EmailFallback)
	}
	if to == "" {
		return errNoEmail
	}
	return s.cfg.Email.SendTo(ctx, to, subject, body)
}

func (s *Server) reviewURL(id int64) string {
	exp := s.cfg.Now().Add(reviewLinkTTL).Unix()
	q := url.Values{"exp": {strconv.FormatInt(exp, 10)}, "sig": {s.cfg.Signer.Sign(reviewPurpose(id), exp)}}
	return fmt.Sprintf("%s/review/%d?%s", s.cfg.PublicURL, id, q.Encode())
}

func reviewPurpose(id int64) string { return "review:" + strconv.FormatInt(id, 10) }

// ---------- owner ----------

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.loginRL.allow(s.clientIP(r), s.cfg.Now()) {
		writeError(w, http.StatusTooManyRequests, "Too many attempts. Try again in a few minutes.")
		return
	}
	var body struct {
		Password string `json:"password"`
		Duck     string `json:"duck"` // empty for the site admin
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request.")
		return
	}
	if !s.passwordMatches(r.Context(), body.Duck, body.Password) {
		writeError(w, http.StatusUnauthorized, "That's not the secret password. Naughty list!")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":  s.cfg.Signer.SessionToken(body.Duck, s.cfg.Now(), ownerTokenTTL),
		"duckId": body.Duck,
	})
}

func (s *Server) passwordMatches(ctx context.Context, duck, password string) bool {
	if duck == store.OwnerDuck {
		return auth.PasswordMatches(password, s.cfg.OwnerPassword)
	}
	if !validDuckID(duck) {
		return false
	}
	d, err := s.store.Duck(ctx, duck)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Printf("login: %v", err)
		}
		return false
	}
	return auth.CheckPassword(password, d.PasswordHash)
}

// ownerHandler handles a request from the logged-in owner of duck.
type ownerHandler func(w http.ResponseWriter, r *http.Request, duck string)

// owner requires a valid session token and passes along which duck it's for.
func (s *Server) owner(next ownerHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		duck, ok := s.sessionDuck(w, r)
		if ok {
			next(w, r, duck)
		}
	}
}

// admin requires a session token for the site admin (the owner of OwnerDuck).
func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		duck, ok := s.sessionDuck(w, r)
		if !ok {
			return
		}
		if duck != store.OwnerDuck {
			writeError(w, http.StatusForbidden, "Only the site admin can do that.")
			return
		}
		next(w, r)
	}
}

func (s *Server) sessionDuck(w http.ResponseWriter, r *http.Request) (string, bool) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = r.URL.Query().Get("t") // for <img src> tags
	}
	duck, ok := s.cfg.Signer.VerifySessionToken(token, s.cfg.Now())
	if ok {
		// A deleted duck's sessions stop working.
		_, err := s.store.Duck(r.Context(), duck)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			serverError(w, err)
			return "", false
		}
		ok = err == nil
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "Please log in again.")
	}
	return duck, ok
}

type ownerRegistration struct {
	store.Registration
	PhotoURL string `json:"photoUrl,omitempty"`
}

func (s *Server) handleListRegistrations(w http.ResponseWriter, r *http.Request, duck string) {
	regs, err := s.store.All(r.Context(), duck)
	if err != nil {
		serverError(w, err)
		return
	}
	token := url.QueryEscape(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	out := make([]ownerRegistration, 0, len(regs))
	for _, reg := range regs {
		o := ownerRegistration{Registration: reg}
		if reg.HasPhoto {
			o.PhotoURL = fmt.Sprintf("%s/api/owner/photos/%d?t=%s", s.cfg.PublicURL, reg.ID, token)
		}
		out = append(out, o)
	}
	writeJSON(w, http.StatusOK, map[string]any{"registrations": out})
}

func (s *Server) handleOwnerPhoto(w http.ResponseWriter, r *http.Request, duck string) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, err := s.ownedRegistration(r.Context(), duck, id); err != nil {
		writePhoto(w, nil, err, "")
		return
	}
	photo, err := s.store.Photo(r.Context(), id)
	writePhoto(w, photo, err, "private, max-age=300")
}

type reviewRequest struct {
	Action         string `json:"action"` // approve | reject_photo | pending | delete
	Name           string `json:"name"`
	PublicLocation string `json:"publicLocation"`
}

// ownedRegistration returns a registration only if it belongs to duck.
func (s *Server) ownedRegistration(ctx context.Context, duck string, id int64) (store.Registration, error) {
	reg, err := s.store.Get(ctx, id)
	if err == nil && reg.DuckID != duck {
		err = store.ErrNotFound
	}
	return reg, err
}

func (s *Server) handleReviewAPI(w http.ResponseWriter, r *http.Request, duck string) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var req reviewRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8192)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request.")
		return
	}
	reg, err := s.ownedRegistration(r.Context(), duck, id)
	if err == nil {
		err = s.applyReview(r.Context(), reg, req)
	}
	if err != nil {
		reviewError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

var errBadAction = errors.New("unknown action")

func (s *Server) applyReview(ctx context.Context, current store.Registration, req reviewRequest) error {
	if req.Action == "delete" {
		return s.store.Delete(ctx, current.ID)
	}
	var status store.Status
	switch req.Action {
	case "approve":
		status = store.StatusApproved
	case "reject_photo":
		status = store.StatusPhotoRejected
	case "pending":
		status = store.StatusPending
	default:
		return errBadAction
	}
	name := orDefault(clean(req.Name), current.Name)
	location := orDefault(clean(req.PublicLocation), current.PublicLocation)
	return s.store.Review(ctx, current.ID, status, truncate(name, 60), truncate(location, 120))
}

func reviewError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "That registration no longer exists.")
	case errors.Is(err, errBadAction):
		writeError(w, http.StatusBadRequest, "Unknown action.")
	default:
		serverError(w, err)
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request, duck string) {
	settings, err := s.store.Settings(r.Context(), duck)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.ownerSettings(r.Context(), duck, settings))
}

type ownerSettings struct {
	store.Settings
	EmailConfigured bool   `json:"emailConfigured"` // the server can send email (SMTP is set up)
	HomePhotoURL    string `json:"homePhotoUrl"`
	DuckID          string `json:"duckId"`
	IsAdmin         bool   `json:"isAdmin"`
	TrailURL        string `json:"trailUrl"`
	SignURL         string `json:"signUrl"`
}

func (s *Server) ownerSettings(ctx context.Context, duck string, settings store.Settings) ownerSettings {
	return ownerSettings{
		Settings:        settings,
		EmailConfigured: s.cfg.Email != nil,
		HomePhotoURL:    s.homePhotoURL(ctx, duck),
		DuckID:          duck,
		IsAdmin:         duck == store.OwnerDuck,
		TrailURL:        s.siteLink("index.html", duck),
		SignURL:         s.siteLink("sign.html", duck),
	}
}

func (s *Server) handleTestEmail(w http.ResponseWriter, r *http.Request, duck string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	err := s.sendEmail(ctx, duck, "🦆 Test from Steal Some Christmas Cheer",
		"Ho ho ho! Email alerts are working. You'll get a message like this whenever someone registers the duck.")
	switch {
	case errors.Is(err, errNoEmail) && s.cfg.Email == nil:
		writeError(w, http.StatusBadRequest, "The server isn't set up to send email yet. Set SMTP_HOST and related settings on the server.")
	case errors.Is(err, errNoEmail):
		writeError(w, http.StatusBadRequest, "Enter an email address and save your settings first.")
	case err != nil:
		log.Printf("test email: %v", err)
		writeError(w, http.StatusBadGateway, "Couldn't send the email: "+err.Error())
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func (s *Server) handlePutSettings(w http.ResponseWriter, r *http.Request, duck string) {
	var settings store.Settings
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&settings); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request.")
		return
	}
	settings, msg := sanitizeSettings(settings)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if err := s.store.SaveSettings(r.Context(), duck, settings); err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.ownerSettings(r.Context(), duck, settings))
}

// sanitizeSettings cleans up owner settings, or returns a message for the
// user if they're invalid.
func sanitizeSettings(settings store.Settings) (store.Settings, string) {
	settings.OwnerName = truncate(clean(settings.OwnerName), 80)
	settings.HomeLocation = truncate(clean(settings.HomeLocation), 120)
	settings.ReturnAddress = truncate(cleanMultiline(settings.ReturnAddress), 300)
	settings.ReturnBy = truncate(clean(settings.ReturnBy), 80)
	settings.Instructions = truncate(cleanMultiline(settings.Instructions), 2000)
	settings.DuckInstructions = truncate(cleanMultiline(settings.DuckInstructions), 2000)
	settings.NotifyEmail = clean(settings.NotifyEmail)
	if settings.NotifyEmail != "" {
		addr, err := mail.ParseAddress(settings.NotifyEmail)
		if err != nil || addr.Name != "" || len(addr.Address) > 254 {
			return settings, "That email address doesn't look right."
		}
		settings.NotifyEmail = addr.Address
	}
	if settings.Phone = clean(settings.Phone); settings.Phone != "" {
		phone, ok := normalizePhone(settings.Phone)
		if !ok {
			return settings, "That phone number doesn't look right. Include the area code, e.g. (801) 555-1234."
		}
		settings.Phone = phone
	}
	return settings, ""
}

// normalizePhone converts a phone number to E.164 form (+ and digits only).
// Ten-digit numbers, or eleven starting with 1, are taken as US/Canada; any
// other number must start with + and its country code.
func normalizePhone(s string) (string, bool) {
	international := strings.HasPrefix(s, "+")
	var digits strings.Builder
	for _, r := range strings.TrimPrefix(s, "+") {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case strings.ContainsRune(" -.()", r):
		default:
			return "", false
		}
	}
	d := digits.String()
	switch {
	case international && len(d) >= 8 && len(d) <= 15 && d[0] != '0':
		return "+" + d, true
	case !international && len(d) == 10:
		return "+1" + d, true
	case !international && len(d) == 11 && d[0] == '1':
		return "+" + d, true
	}
	return "", false
}

// ---------- helpers ----------

var duckIDPattern = regexp.MustCompile(`^[a-z0-9]{4,32}$`)

func validDuckID(id string) bool { return duckIDPattern.MatchString(id) }

// duckParam resolves a duck ID from a request ("" is the admin's duck). If
// there's no such duck it writes a 404 and returns false.
func (s *Server) duckParam(w http.ResponseWriter, r *http.Request, id string) (string, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == store.OwnerDuck {
		return id, true
	}
	if validDuckID(id) {
		_, err := s.store.Duck(r.Context(), id)
		if err == nil {
			return id, true
		}
		if !errors.Is(err, store.ErrNotFound) {
			serverError(w, err)
			return "", false
		}
	}
	writeError(w, http.StatusNotFound, "We couldn't find that duck. Check the link on the sign.")
	return "", false
}

// siteLink returns the URL of a page on the website for a duck.
func (s *Server) siteLink(page, duck string) string {
	link := strings.TrimSuffix(s.cfg.SiteURL, "/") + "/" + page
	if duck != store.OwnerDuck {
		link += "?id=" + url.QueryEscape(duck)
	}
	return link
}

func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && slices.Contains(s.cfg.AllowedOrigins, origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			h.Set("Access-Control-Max-Age", "86400")
			h.Add("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.TrustProxy {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			first, _, _ := strings.Cut(fwd, ",")
			return strings.TrimSpace(first)
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

var houseNumber = regexp.MustCompile(`^\s*[0-9]+[A-Za-z]?(-[0-9A-Za-z]+)?\s+`)
var unitSuffix = regexp.MustCompile(`(?i)[\s,]+(apt|apartment|unit|suite|ste|#)\.?\s*\S*\s*$`)

// PublicLocation turns a full street address into something safe to show
// publicly: the street name and city, without the house number or unit.
func PublicLocation(street, city string) string {
	name := houseNumber.ReplaceAllString(street, "")
	name = strings.TrimSpace(unitSuffix.ReplaceAllString(name, ""))
	switch {
	case name == "":
		return city
	case city == "":
		return name
	default:
		return name + ", " + city
	}
}

func validate(r store.Registration) string {
	switch {
	case r.Name == "":
		return "Who are you, mysterious duck thief? Please enter a name."
	case r.Street == "":
		return "Please enter the street address where the duck now lives."
	case r.City == "":
		return "Please enter your city."
	case utf8.RuneCountInString(r.Name) > 60:
		return "That name is a bit long. 60 characters max, please."
	case utf8.RuneCountInString(r.Street) > 120, utf8.RuneCountInString(r.City) > 60:
		return "That address is a bit long."
	case utf8.RuneCountInString(r.Message) > 280:
		return "Your message is a bit long. 280 characters max, please."
	}
	return ""
}

func clean(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

func cleanMultiline(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return 0, false
	}
	return id, true
}

func writePhoto(w http.ResponseWriter, photo []byte, err error, cacheControl string) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if err != nil {
		serverError(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", cacheControl)
	_, _ = w.Write(photo)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func serverError(w http.ResponseWriter, err error) {
	log.Printf("error: %v", err)
	writeError(w, http.StatusInternalServerError, "Something went wrong at the North Pole. Please try again.")
}
