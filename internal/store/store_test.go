package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/smarty/gunit"
	"github.com/smarty/gunit/assert/should"
)

func TestStoreFixture(t *testing.T) {
	gunit.Run(new(StoreFixture), t)
}

type StoreFixture struct {
	*gunit.Fixture
	store *Store
	ctx   context.Context
}

func (this *StoreFixture) Setup() {
	st, err := Open(filepath.Join(this.T().(*testing.T).TempDir(), "duck.db"))
	this.So(err, should.BeNil)
	this.store = st
	this.ctx = context.Background()
}

func (this *StoreFixture) Teardown() {
	_ = this.store.Close()
}

func (this *StoreFixture) add(name string, status Status) int64 {
	return this.addTo(OwnerDuck, name, status)
}

func (this *StoreFixture) addTo(duck, name string, status Status) int64 {
	id, err := this.store.Create(this.ctx, Registration{
		DuckID: duck, CreatedAt: time.Now(), Name: name, Street: "1 Elm St", City: "Town", PublicLocation: "Elm St, Town",
	}, []byte("jpeg"))
	this.So(err, should.BeNil)
	if status != StatusPending {
		this.So(this.store.Review(this.ctx, id, status, name, "Elm St, Town"), should.BeNil)
	}
	return id
}

func (this *StoreFixture) names(trail []Registration) []string {
	var out []string
	for _, r := range trail {
		out = append(out, r.Name)
	}
	return out
}

func (this *StoreFixture) TestEmptyTrail() {
	trail, total, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(trail, should.BeEmpty)
	this.So(total, should.Equal, 0)
}

func (this *StoreFixture) TestNewestRegistrationIsHiddenEvenWhenApproved() {
	this.add("first", StatusApproved)
	this.add("second", StatusApproved)

	trail, total, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"first"})
	this.So(total, should.Equal, 2)
}

func (this *StoreFixture) TestPendingNewestStillHidesItselfAndRevealsPrevious() {
	this.add("first", StatusApproved)
	this.add("second", StatusPending)

	trail, _, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"first"})
}

func (this *StoreFixture) TestPendingEntriesAreNeverPublic() {
	this.add("first", StatusPending)
	this.add("second", StatusApproved)
	this.add("third", StatusApproved)

	trail, _, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"second"})
}

func (this *StoreFixture) TestPhotoRejectedEntriesArePublicWithoutPhoto() {
	first := this.add("first", StatusPhotoRejected)
	this.add("second", StatusApproved)

	trail, _, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"first"})

	_, err = this.store.PublicPhoto(this.ctx, OwnerDuck, first, false)
	this.So(errors.Is(err, ErrNotFound), should.BeTrue)
}

func (this *StoreFixture) TestRevealAllShowsNewest() {
	this.add("first", StatusApproved)
	last := this.add("second", StatusApproved)

	trail, _, err := this.store.PublicTrail(this.ctx, OwnerDuck, true)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"first", "second"})

	photo, err := this.store.PublicPhoto(this.ctx, OwnerDuck, last, true)
	this.So(err, should.BeNil)
	this.So(string(photo), should.Equal, "jpeg")
}

func (this *StoreFixture) TestNewestPhotoIsNotPublic() {
	first := this.add("first", StatusApproved)
	last := this.add("second", StatusApproved)

	_, err := this.store.PublicPhoto(this.ctx, OwnerDuck, last, false)
	this.So(errors.Is(err, ErrNotFound), should.BeTrue)

	photo, err := this.store.PublicPhoto(this.ctx, OwnerDuck, first, false)
	this.So(err, should.BeNil)
	this.So(string(photo), should.Equal, "jpeg")
}

func (this *StoreFixture) TestDeletingSpamRevealsNothingNew() {
	this.add("first", StatusApproved)
	this.add("holder", StatusApproved)
	spam := this.add("spam", StatusPending)

	this.So(this.store.Delete(this.ctx, spam), should.BeNil)

	trail, _, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"first"})
}

func (this *StoreFixture) TestSettingsRoundTrip() {
	empty, err := this.store.Settings(this.ctx, OwnerDuck)
	this.So(err, should.BeNil)
	this.So(empty, should.Equal, Settings{})

	want := Settings{OwnerName: "The Smiths", ReturnAddress: "1 Main\nTown", RevealAll: true}
	this.So(this.store.SaveSettings(this.ctx, OwnerDuck, want), should.BeNil)
	got, err := this.store.Settings(this.ctx, OwnerDuck)
	this.So(err, should.BeNil)
	this.So(got, should.Equal, want)
}

func (this *StoreFixture) invite(code string) {
	now := time.Now()
	this.So(this.store.CreateInvite(this.ctx, Invite{Code: code, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}), should.BeNil)
}

func (this *StoreFixture) newDuck(id, invite string) error {
	return this.store.CreateDuck(this.ctx, invite, Duck{ID: id, CreatedAt: time.Now(), PasswordHash: "hash"}, Settings{OwnerName: "Owner " + id})
}

func (this *StoreFixture) TestInviteCreatesDuckOnce() {
	this.invite("code1")
	this.So(this.newDuck("duck1", "code1"), should.BeNil)
	this.So(this.newDuck("duck2", "code1"), should.Equal, ErrInviteInvalid)
	this.So(this.newDuck("duck3", "nope"), should.Equal, ErrInviteInvalid)

	duck, err := this.store.Duck(this.ctx, "duck1")
	this.So(err, should.BeNil)
	this.So(duck.PasswordHash, should.Equal, "hash")
	_, err = this.store.Duck(this.ctx, "duck2")
	this.So(err, should.Equal, ErrNotFound)

	settings, _ := this.store.Settings(this.ctx, "duck1")
	this.So(settings.OwnerName, should.Equal, "Owner duck1")
	open, _ := this.store.OpenInvites(this.ctx, time.Now())
	this.So(open, should.BeEmpty)
}

func (this *StoreFixture) TestExpiredInviteCantBeUsed() {
	past := time.Now().Add(-2 * time.Hour)
	this.So(this.store.CreateInvite(this.ctx, Invite{Code: "old", CreatedAt: past, ExpiresAt: past.Add(time.Hour)}), should.BeNil)
	this.So(this.newDuck("duck1", "old"), should.Equal, ErrInviteInvalid)
	ok, _ := this.store.InviteIsOpen(this.ctx, "old", time.Now())
	this.So(ok, should.BeFalse)
}

func (this *StoreFixture) TestEachDuckHasItsOwnTrail() {
	this.invite("code1")
	this.So(this.newDuck("duck1", "code1"), should.BeNil)

	this.add("owner first", StatusApproved)
	this.addTo("duck1", "tenant first", StatusApproved)
	this.add("owner second", StatusApproved)
	this.addTo("duck1", "tenant second", StatusApproved)
	this.addTo("duck1", "tenant third", StatusApproved)

	trail, total, err := this.store.PublicTrail(this.ctx, OwnerDuck, false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"owner first"})
	this.So(total, should.Equal, 2)

	trail, total, err = this.store.PublicTrail(this.ctx, "duck1", false)
	this.So(err, should.BeNil)
	this.So(this.names(trail), should.Equal, []string{"tenant first", "tenant second"})
	this.So(total, should.Equal, 3)

	all, _ := this.store.All(this.ctx, OwnerDuck)
	this.So(all, should.HaveLength, 2)
}

func (this *StoreFixture) TestDeleteDuckRemovesEverything() {
	this.invite("code1")
	this.So(this.newDuck("duck1", "code1"), should.BeNil)
	this.addTo("duck1", "tenant", StatusApproved)
	this.add("owner", StatusApproved)
	this.So(this.store.SaveImage(this.ctx, HomePhotoName("duck1"), []byte("x"), time.Now()), should.BeNil)

	ducks, _ := this.store.Ducks(this.ctx)
	this.So(ducks, should.HaveLength, 1)
	this.So(ducks[0].Registrations, should.Equal, 1)
	this.So(ducks[0].OwnerName, should.Equal, "Owner duck1")

	this.So(this.store.DeleteDuck(this.ctx, "duck1"), should.BeNil)
	this.So(this.store.DeleteDuck(this.ctx, "duck1"), should.Equal, ErrNotFound)
	this.So(this.store.DeleteDuck(this.ctx, OwnerDuck), should.NotBeNil)

	ducks, _ = this.store.Ducks(this.ctx)
	this.So(ducks, should.BeEmpty)
	tenant, _ := this.store.All(this.ctx, "duck1")
	this.So(tenant, should.BeEmpty)
	owner, _ := this.store.All(this.ctx, OwnerDuck)
	this.So(owner, should.HaveLength, 1)
	_, err := this.store.Image(this.ctx, HomePhotoName("duck1"))
	this.So(err, should.Equal, ErrNotFound)
}

func (this *StoreFixture) TestOwnerDuckAlwaysExists() {
	duck, err := this.store.Duck(this.ctx, OwnerDuck)
	this.So(err, should.BeNil)
	this.So(duck.ID, should.Equal, OwnerDuck)
}

func (this *StoreFixture) TestMigratesSingleDuckDatabase() {
	path := filepath.Join(this.T().(*testing.T).TempDir(), "old.db")
	legacy, err := sql.Open("sqlite", "file:"+path)
	this.So(err, should.BeNil)
	_, err = legacy.Exec(`
		CREATE TABLE registrations (
			id INTEGER PRIMARY KEY AUTOINCREMENT, created_at INTEGER NOT NULL, name TEXT NOT NULL,
			street TEXT NOT NULL, city TEXT NOT NULL, public_location TEXT NOT NULL,
			message TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, photo BLOB);
		CREATE TABLE settings (id INTEGER PRIMARY KEY CHECK (id = 1), data TEXT NOT NULL);
		INSERT INTO registrations (created_at, name, street, city, public_location, status, photo)
			VALUES (1, 'first', '1 Elm', 'Town', 'Elm, Town', 'approved', x'00'),
			       (2, 'second', '2 Elm', 'Town', 'Elm, Town', 'approved', x'00');
		INSERT INTO settings (id, data) VALUES (1, '{"ownerName":"The Smiths"}');`)
	this.So(err, should.BeNil)
	_ = legacy.Close()

	for range 2 { // migrating twice is harmless
		st, err := Open(path)
		this.So(err, should.BeNil)
		trail, total, err := st.PublicTrail(this.ctx, OwnerDuck, false)
		this.So(err, should.BeNil)
		this.So(this.names(trail), should.Equal, []string{"first"})
		this.So(total, should.Equal, 2)
		settings, _ := st.Settings(this.ctx, OwnerDuck)
		this.So(settings.OwnerName, should.Equal, "The Smiths")
		_ = st.Close()
	}
}
