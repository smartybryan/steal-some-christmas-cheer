// Package store persists ducks, their registrations, and owner settings in SQLite.
//
// Several ducks can be tracked at once. The site admin's duck has the ID
// OwnerDuck (the empty string), so everything created before ducks had IDs
// belongs to it. Other ducks are created from single-use invites.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Status is the moderation state of a registration.
type Status string

const (
	StatusPending       Status = "pending"        // waiting for the owner to vet it
	StatusApproved      Status = "approved"       // entry and photo are public
	StatusPhotoRejected Status = "photo_rejected" // entry is public, photo is not
)

// ErrNotFound is returned when a registration, duck, or image does not exist.
var ErrNotFound = errors.New("not found")

// ErrInviteInvalid is returned when an invite is unknown, used, or expired.
var ErrInviteInvalid = errors.New("invite is invalid, used, or expired")

// OwnerDuck is the ID of the site admin's duck. It always exists and has no
// stored password (the admin logs in with OWNER_PASSWORD).
const OwnerDuck = ""

// Duck is a tenant: one duck with its own trail, settings, and owner login.
type Duck struct {
	ID           string
	CreatedAt    time.Time
	PasswordHash string
}

// DuckSummary describes a duck for the admin's list of ducks.
type DuckSummary struct {
	ID               string     `json:"id"`
	CreatedAt        time.Time  `json:"createdAt"`
	OwnerName        string     `json:"ownerName"`
	HomeLocation     string     `json:"homeLocation"`
	NotifyEmail      string     `json:"notifyEmail"`
	Registrations    int        `json:"registrations"`
	Pending          int        `json:"pending"`
	LastRegistration *time.Time `json:"lastRegistration,omitempty"`
}

// Invite lets someone create a new duck. Each invite can be used once.
type Invite struct {
	Code      string    `json:"code"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// Registration is one stop on the duck's journey.
type Registration struct {
	ID             int64     `json:"id"`
	DuckID         string    `json:"-"`
	CreatedAt      time.Time `json:"createdAt"`
	Name           string    `json:"name"`
	Street         string    `json:"street"`
	City           string    `json:"city"`
	PublicLocation string    `json:"publicLocation"`
	Message        string    `json:"message"`
	Status         Status    `json:"status"`
	HasPhoto       bool      `json:"hasPhoto"`
}

// Settings are configured by each duck's owner. Everything except NotifyEmail
// and Phone is shown publicly; use Public to get the shareable subset. The
// email and phone are shared only as the owner's contact on the register page
// (see Contact).
type Settings struct {
	OwnerName     string `json:"ownerName"`
	HomeLocation  string `json:"homeLocation"`
	ReturnAddress string `json:"returnAddress"`
	ReturnBy      string `json:"returnBy"`
	Instructions  string `json:"instructions"`
	// DuckInstructions tell whoever has the duck how to steal and set it up;
	// they are shown on the register page.
	DuckInstructions string `json:"duckInstructions"`
	RevealAll        bool   `json:"revealAll"`
	NotifyEmail      string `json:"notifyEmail,omitempty"` // private: where new-registration alerts go
	Phone            string `json:"phone,omitempty"`       // private: owner's phone number in E.164 form, e.g. +18015551234
}

// Public returns the settings with private fields cleared.
func (s Settings) Public() Settings {
	s.NotifyEmail = ""
	s.Phone = ""
	return s
}

// Contact is how whoever has the duck can reach its owner.
type Contact struct {
	Email string `json:"email,omitempty"`
	Phone string `json:"phone,omitempty"`
}

// Contact returns the owner's contact details for the register page.
func (s Settings) Contact() Contact {
	return Contact{Email: s.NotifyEmail, Phone: s.Phone}
}

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS registrations (
	id              INTEGER PRIMARY KEY AUTOINCREMENT,
	created_at      INTEGER NOT NULL,
	name            TEXT NOT NULL,
	street          TEXT NOT NULL,
	city            TEXT NOT NULL,
	public_location TEXT NOT NULL,
	message         TEXT NOT NULL DEFAULT '',
	status          TEXT NOT NULL,
	photo           BLOB
);
CREATE TABLE IF NOT EXISTS settings ( -- legacy single-duck settings, copied into duck_settings
	id   INTEGER PRIMARY KEY CHECK (id = 1),
	data TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS duck_settings (
	duck_id TEXT PRIMARY KEY,
	data    TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ducks (
	id            TEXT PRIMARY KEY,
	created_at    INTEGER NOT NULL,
	password_hash TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS invites (
	code       TEXT PRIMARY KEY,
	note       TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	used_at    INTEGER,
	duck_id    TEXT
);
CREATE TABLE IF NOT EXISTS images (
	name       TEXT PRIMARY KEY,
	updated_at INTEGER NOT NULL,
	data       BLOB NOT NULL
);`

// HomePhotoName returns the name of the image shown at the start of a duck's
// trail (its Duck HQ photo).
func HomePhotoName(duckID string) string {
	if duckID == OwnerDuck {
		return "home"
	}
	return "home:" + duckID
}

// Open opens (and if needed creates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite allows a single writer; keep it simple and safe.
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate upgrades a single-duck database: existing registrations and
// settings become the admin's duck (OwnerDuck), so nothing visible changes.
func migrate(db *sql.DB) error {
	var hasDuckID bool
	err := db.QueryRow(`SELECT COUNT(*) > 0 FROM pragma_table_info('registrations') WHERE name = 'duck_id'`).Scan(&hasDuckID)
	if err != nil {
		return err
	}
	if !hasDuckID {
		if _, err := db.Exec(`ALTER TABLE registrations ADD COLUMN duck_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	_, err = db.Exec(`
		CREATE INDEX IF NOT EXISTS registrations_duck ON registrations (duck_id, id);
		INSERT OR IGNORE INTO duck_settings (duck_id, data) SELECT '', data FROM settings WHERE id = 1;`)
	return err
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Create stores a new pending registration for r.DuckID with its photo and
// returns its ID.
func (s *Store) Create(ctx context.Context, r Registration, photo []byte) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO registrations (duck_id, created_at, name, street, city, public_location, message, status, photo)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.DuckID, r.CreatedAt.Unix(), r.Name, r.Street, r.City, r.PublicLocation, r.Message, StatusPending, photo)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

const selectColumns = `id, duck_id, created_at, name, street, city, public_location, message, status, length(photo) > 0`

func scan(row interface{ Scan(...any) error }) (Registration, error) {
	var r Registration
	var created int64
	var hasPhoto sql.NullBool
	err := row.Scan(&r.ID, &r.DuckID, &created, &r.Name, &r.Street, &r.City, &r.PublicLocation, &r.Message, &r.Status, &hasPhoto)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	r.CreatedAt = time.Unix(created, 0).UTC()
	r.HasPhoto = hasPhoto.Bool
	return r, err
}

func (s *Store) query(ctx context.Context, q string, args ...any) ([]Registration, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Registration
	for rows.Next() {
		r, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get returns one registration.
func (s *Store) Get(ctx context.Context, id int64) (Registration, error) {
	return scan(s.db.QueryRowContext(ctx, `SELECT `+selectColumns+` FROM registrations WHERE id = ?`, id))
}

// All returns every registration for a duck, newest first (for its owner).
func (s *Store) All(ctx context.Context, duckID string) ([]Registration, error) {
	return s.query(ctx, `SELECT `+selectColumns+` FROM registrations WHERE duck_id = ? ORDER BY id DESC`, duckID)
}

// visibleClause selects a duck's registrations the public may see: the ones
// its owner has vetted. Parameter: duck ID.
const visibleClause = `duck_id = ? AND status IN ('approved', 'photo_rejected')`

// PublicTrail returns the stops of a duck the public may see, oldest first,
// along with the total number of times that duck has been stolen.
func (s *Store) PublicTrail(ctx context.Context, duckID string) ([]Registration, int, error) {
	trail, err := s.query(ctx, `SELECT `+selectColumns+` FROM registrations WHERE `+visibleClause+` ORDER BY id`, duckID)
	if err != nil {
		return nil, 0, err
	}
	var total int
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM registrations WHERE duck_id = ?`, duckID).Scan(&total)
	return trail, total, err
}

// HolderIsSecret reports whether a duck's newest registration is still
// waiting to be vetted, so its current holder is not yet public.
func (s *Store) HolderIsSecret(ctx context.Context, duckID string) (bool, error) {
	var status Status
	err := s.db.QueryRowContext(ctx,
		`SELECT status FROM registrations WHERE duck_id = ? ORDER BY id DESC LIMIT 1`, duckID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return status == StatusPending, err
}

// Photo returns the stored photo for a registration.
func (s *Store) Photo(ctx context.Context, id int64) ([]byte, error) {
	var photo []byte
	err := s.db.QueryRowContext(ctx, `SELECT photo FROM registrations WHERE id = ?`, id).Scan(&photo)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(photo) == 0) {
		return nil, ErrNotFound
	}
	return photo, err
}

// PublicPhoto returns a photo only if the public is allowed to see it.
func (s *Store) PublicPhoto(ctx context.Context, duckID string, id int64) ([]byte, error) {
	var photo []byte
	err := s.db.QueryRowContext(ctx,
		`SELECT photo FROM registrations WHERE id = ? AND status = 'approved' AND `+visibleClause,
		id, duckID).Scan(&photo)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(photo) == 0) {
		return nil, ErrNotFound
	}
	return photo, err
}

// Review sets the moderation status and public-facing fields of a registration.
func (s *Store) Review(ctx context.Context, id int64, status Status, name, publicLocation string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE registrations SET status = ?, name = ?, public_location = ? WHERE id = ?`,
		status, name, publicLocation, id)
	return mustAffect(res, err)
}

// Delete permanently removes a registration (for spam).
func (s *Store) Delete(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM registrations WHERE id = ?`, id)
	return mustAffect(res, err)
}

func mustAffect(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Settings returns a duck's owner settings (zero value if never saved).
func (s *Store) Settings(ctx context.Context, duckID string) (Settings, error) {
	var settings Settings
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM duck_settings WHERE duck_id = ?`, duckID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return settings, nil
	}
	if err != nil {
		return settings, err
	}
	return settings, json.Unmarshal([]byte(data), &settings)
}

// SaveImage stores (or replaces) a named image.
func (s *Store) SaveImage(ctx context.Context, name string, data []byte, now time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO images (name, updated_at, data) VALUES (?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET updated_at = excluded.updated_at, data = excluded.data`,
		name, now.UnixNano(), data)
	return err
}

// Image returns a named image.
func (s *Store) Image(ctx context.Context, name string) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, `SELECT data FROM images WHERE name = ?`, name).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return data, err
}

// ImageVersion returns a value that changes whenever the image changes, for
// cache-busting URLs. ok is false if the image doesn't exist.
func (s *Store) ImageVersion(ctx context.Context, name string) (version int64, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT updated_at FROM images WHERE name = ?`, name).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return version, err == nil, err
}

// DeleteImage removes a named image (no error if it doesn't exist).
func (s *Store) DeleteImage(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM images WHERE name = ?`, name)
	return err
}

// SaveSettings replaces a duck's owner settings.
func (s *Store) SaveSettings(ctx context.Context, duckID string, settings Settings) error {
	return saveSettings(ctx, s.db, duckID, settings)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func saveSettings(ctx context.Context, db execer, duckID string, settings Settings) error {
	data, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO duck_settings (duck_id, data) VALUES (?, ?)
		 ON CONFLICT(duck_id) DO UPDATE SET data = excluded.data`, duckID, string(data))
	return err
}

// ---------- ducks and invites ----------

// Duck returns a duck by ID. The admin's duck (OwnerDuck) always exists.
func (s *Store) Duck(ctx context.Context, id string) (Duck, error) {
	if id == OwnerDuck {
		return Duck{ID: OwnerDuck}, nil
	}
	d := Duck{ID: id}
	var created int64
	err := s.db.QueryRowContext(ctx, `SELECT created_at, password_hash FROM ducks WHERE id = ?`, id).Scan(&created, &d.PasswordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	d.CreatedAt = time.Unix(created, 0).UTC()
	return d, err
}

// CreateDuck uses an invite to create a new duck with its initial settings.
// It returns ErrInviteInvalid if the invite is unknown, used, or expired.
func (s *Store) CreateDuck(ctx context.Context, inviteCode string, d Duck, settings Settings) error {
	if d.ID == OwnerDuck {
		return errors.New("a new duck needs an ID")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE invites SET used_at = ?, duck_id = ? WHERE code = ? AND used_at IS NULL AND expires_at > ?`,
		d.CreatedAt.Unix(), d.ID, inviteCode, d.CreatedAt.Unix())
	if err := mustAffect(res, err); errors.Is(err, ErrNotFound) {
		return ErrInviteInvalid
	} else if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ducks (id, created_at, password_hash) VALUES (?, ?, ?)`,
		d.ID, d.CreatedAt.Unix(), d.PasswordHash); err != nil {
		return err
	}
	if err := saveSettings(ctx, tx, d.ID, settings); err != nil {
		return err
	}
	return tx.Commit()
}

// Ducks lists every duck other than the admin's, newest first.
func (s *Store) Ducks(ctx context.Context) ([]DuckSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.created_at, COALESCE(ds.data, '{}'),
		       COUNT(r.id), COALESCE(SUM(r.status = 'pending'), 0), MAX(r.created_at)
		FROM ducks d
		LEFT JOIN duck_settings ds ON ds.duck_id = d.id
		LEFT JOIN registrations r ON r.duck_id = d.id
		GROUP BY d.id
		ORDER BY d.created_at DESC, d.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []DuckSummary{}
	for rows.Next() {
		var d DuckSummary
		var created int64
		var data string
		var last sql.NullInt64
		if err := rows.Scan(&d.ID, &created, &data, &d.Registrations, &d.Pending, &last); err != nil {
			return nil, err
		}
		var settings Settings
		if err := json.Unmarshal([]byte(data), &settings); err != nil {
			return nil, err
		}
		d.CreatedAt = time.Unix(created, 0).UTC()
		d.OwnerName, d.HomeLocation, d.NotifyEmail = settings.OwnerName, settings.HomeLocation, settings.NotifyEmail
		if last.Valid {
			t := time.Unix(last.Int64, 0).UTC()
			d.LastRegistration = &t
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteDuck permanently removes a duck with its registrations, photos, and
// settings. The admin's duck can't be deleted.
func (s *Store) DeleteDuck(ctx context.Context, id string) error {
	if id == OwnerDuck {
		return errors.New("the admin's duck can't be deleted")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM ducks WHERE id = ?`, id)
	if err := mustAffect(res, err); err != nil {
		return err
	}
	for _, q := range []string{
		`DELETE FROM registrations WHERE duck_id = ?`,
		`DELETE FROM duck_settings WHERE duck_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM images WHERE name = ?`, HomePhotoName(id)); err != nil {
		return err
	}
	return tx.Commit()
}

// CreateInvite stores a new invite.
func (s *Store) CreateInvite(ctx context.Context, inv Invite) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO invites (code, note, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		inv.Code, inv.Note, inv.CreatedAt.Unix(), inv.ExpiresAt.Unix())
	return err
}

// OpenInvites returns invites that are unused and unexpired, newest first.
func (s *Store) OpenInvites(ctx context.Context, now time.Time) ([]Invite, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT code, note, created_at, expires_at FROM invites
		 WHERE used_at IS NULL AND expires_at > ? ORDER BY created_at DESC, code`, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invite{}
	for rows.Next() {
		var inv Invite
		var created, expires int64
		if err := rows.Scan(&inv.Code, &inv.Note, &created, &expires); err != nil {
			return nil, err
		}
		inv.CreatedAt, inv.ExpiresAt = time.Unix(created, 0).UTC(), time.Unix(expires, 0).UTC()
		out = append(out, inv)
	}
	return out, rows.Err()
}

// InviteIsOpen reports whether an invite can still be used.
func (s *Store) InviteIsOpen(ctx context.Context, code string, now time.Time) (bool, error) {
	var open bool
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) > 0 FROM invites WHERE code = ? AND used_at IS NULL AND expires_at > ?`, code, now.Unix()).Scan(&open)
	return open, err
}

// DeleteInvite revokes an unused invite.
func (s *Store) DeleteInvite(ctx context.Context, code string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM invites WHERE code = ? AND used_at IS NULL`, code)
	return mustAffect(res, err)
}
