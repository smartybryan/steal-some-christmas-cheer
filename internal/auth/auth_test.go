package auth

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/smarty/gunit"
	"github.com/smarty/gunit/assert/should"
)

func TestAuthFixture(t *testing.T) {
	gunit.Run(new(AuthFixture), t)
}

type AuthFixture struct {
	*gunit.Fixture
	signer Signer
	now    time.Time
}

func (this *AuthFixture) Setup() {
	this.signer = NewSigner([]byte("secret"))
	this.now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
}

func (this *AuthFixture) verify(token string, at time.Time) (string, bool) {
	return this.signer.VerifySessionToken(token, at)
}

func (this *AuthFixture) TestAdminTokenIsValidUntilExpiry() {
	token := this.signer.SessionToken("", this.now, time.Hour)
	duck, ok := this.verify(token, this.now.Add(59*time.Minute))
	this.So(ok, should.BeTrue)
	this.So(duck, should.Equal, "")
	_, ok = this.verify(token, this.now.Add(61*time.Minute))
	this.So(ok, should.BeFalse)
}

func (this *AuthFixture) TestAdminTokenKeepsOriginalFormat() {
	// Tokens issued before ducks had IDs must keep working.
	exp := this.now.Add(time.Hour).Unix()
	legacy := strconv.FormatInt(exp, 10) + "." + this.signer.Sign("owner-session", exp)
	this.So(this.signer.SessionToken("", this.now, time.Hour), should.Equal, legacy)
}

func (this *AuthFixture) TestDuckTokenIsBoundToItsDuck() {
	token := this.signer.SessionToken("abc123", this.now, time.Hour)
	duck, ok := this.verify(token, this.now)
	this.So(ok, should.BeTrue)
	this.So(duck, should.Equal, "abc123")

	_, ok = this.verify("other1"+strings.TrimPrefix(token, "abc123"), this.now)
	this.So(ok, should.BeFalse)
	_, ok = this.verify(strings.TrimPrefix(token, "abc123."), this.now) // can't become the admin
	this.So(ok, should.BeFalse)
}

func (this *AuthFixture) TestTamperedOrForeignTokensAreRejected() {
	token := this.signer.SessionToken("", this.now, time.Hour)
	other := NewSigner([]byte("other")).SessionToken("", this.now, time.Hour)
	for _, bad := range []string{other, token + "0", "garbage", "", ".1.2", "a.b.c.d"} {
		_, ok := this.verify(bad, this.now)
		this.So(ok, should.BeFalse)
	}
}

func (this *AuthFixture) TestPasswordHashing() {
	hash, err := HashPassword("sleigh bells")
	this.So(err, should.BeNil)
	this.So(hash, should.StartWith, "pbkdf2-sha256$")
	this.So(CheckPassword("sleigh bells", hash), should.BeTrue)
	this.So(CheckPassword("sleigh bell", hash), should.BeFalse)
	this.So(CheckPassword("sleigh bells", "garbage"), should.BeFalse)

	again, _ := HashPassword("sleigh bells")
	this.So(again, should.NotEqual, hash) // salted
}

func (this *AuthFixture) TestSignatureIsBoundToPurpose() {
	exp := this.now.Add(time.Hour).Unix()
	sig := this.signer.Sign("review:1", exp)
	this.So(this.signer.Verify("review:1", exp, sig, this.now), should.BeTrue)
	this.So(this.signer.Verify("review:2", exp, sig, this.now), should.BeFalse)
	this.So(this.signer.Verify("review:1", exp+1, sig, this.now), should.BeFalse)
}

func (this *AuthFixture) TestPasswordMatches() {
	this.So(PasswordMatches("ho ho ho", "ho ho ho"), should.BeTrue)
	this.So(PasswordMatches("ho ho", "ho ho ho"), should.BeFalse)
}
