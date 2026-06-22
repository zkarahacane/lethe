package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// findCookie returns the parsed Set-Cookie with the given name from a recorder.
func findCookie(t *testing.T, rec *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	res := rec.Result()
	for _, c := range res.Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no Set-Cookie named %q (got %d cookies)", name, len(res.Cookies()))
	return nil
}

func sampleIssued() IssuedSession {
	now := time.Now().UTC()
	return IssuedSession{
		ID:                "opaque-session-id-value",
		CSRFToken:         "opaque-csrf-token-value",
		IdleExpiresAt:     now.Add(30 * time.Minute),
		AbsoluteExpiresAt: now.Add(12 * time.Hour),
	}
}

func TestSetSessionCookie_FlagsAndValue(t *testing.T) {
	rec := httptest.NewRecorder()
	cfg := CookieConfig{} // defaults: Secure stays on
	SetSessionCookie(rec, sampleIssued(), cfg)

	c := findCookie(t, rec, sessionCookieName)
	assert.Equal(t, "opaque-session-id-value", c.Value)
	assert.True(t, c.HttpOnly, "session cookie must be HttpOnly")
	assert.True(t, c.Secure, "session cookie must be Secure by default")
	assert.Equal(t, http.SameSiteStrictMode, c.SameSite, "session cookie must be SameSite=Strict")
	assert.Equal(t, "/", c.Path)
	assert.Greater(t, c.MaxAge, 0, "session cookie MaxAge derives from the absolute expiry (>0)")
}

func TestSetCSRFCookie_NotHttpOnlyButSecureStrict(t *testing.T) {
	rec := httptest.NewRecorder()
	cfg := CookieConfig{}
	SetCSRFCookie(rec, sampleIssued(), cfg)

	c := findCookie(t, rec, csrfCookieName)
	assert.Equal(t, "opaque-csrf-token-value", c.Value)
	assert.False(t, c.HttpOnly, "CSRF cookie must be JS-readable (double-submit contract) — HttpOnly=false")
	assert.True(t, c.Secure, "CSRF cookie must still be Secure")
	assert.Equal(t, http.SameSiteStrictMode, c.SameSite)
	assert.Equal(t, "/", c.Path)
}

func TestClearSessionCookie_MaxAgeNegative(t *testing.T) {
	rec := httptest.NewRecorder()
	cfg := CookieConfig{}
	ClearSessionCookie(rec, cfg)

	c := findCookie(t, rec, sessionCookieName)
	assert.Less(t, c.MaxAge, 0, "logout clear sets MaxAge<0")
	assert.Equal(t, "", c.Value)
	assert.True(t, c.HttpOnly)
	assert.True(t, c.Secure)
	assert.Equal(t, http.SameSiteStrictMode, c.SameSite)
	assert.Equal(t, "/", c.Path)
}

func TestClearCSRFCookie_MaxAgeNegative(t *testing.T) {
	rec := httptest.NewRecorder()
	cfg := CookieConfig{}
	ClearCSRFCookie(rec, cfg)

	c := findCookie(t, rec, csrfCookieName)
	assert.Less(t, c.MaxAge, 0)
	assert.Equal(t, "", c.Value)
	assert.False(t, c.HttpOnly, "the cleared CSRF cookie keeps the JS-readable shape")
	assert.True(t, c.Secure)
}

func TestVerifyCSRF_MatchAndMismatch(t *testing.T) {
	expected := "the-real-csrf-token"

	// Match.
	rMatch := httptest.NewRequest(http.MethodPost, "/", nil)
	rMatch.Header.Set(csrfHeaderName, expected)
	assert.True(t, VerifyCSRF(rMatch, expected))

	// Mismatch.
	rBad := httptest.NewRequest(http.MethodPost, "/", nil)
	rBad.Header.Set(csrfHeaderName, "wrong-token")
	assert.False(t, VerifyCSRF(rBad, expected))

	// Missing header.
	rMissing := httptest.NewRequest(http.MethodPost, "/", nil)
	assert.False(t, VerifyCSRF(rMissing, expected), "missing X-CSRF-Token must fail")

	// Empty expected is never accepted (defensive).
	rEmpty := httptest.NewRequest(http.MethodPost, "/", nil)
	rEmpty.Header.Set(csrfHeaderName, "")
	assert.False(t, VerifyCSRF(rEmpty, ""), "empty token must never verify")
}

func TestSetSessionCookie_DevInsecureOverride(t *testing.T) {
	// The dev-only escape hatch flips Secure off ONLY when explicitly set.
	rec := httptest.NewRecorder()
	cfg := CookieConfig{InsecureCookies: true}
	SetSessionCookie(rec, sampleIssued(), cfg)

	c := findCookie(t, rec, sessionCookieName)
	assert.False(t, c.Secure, "explicit dev override disables Secure")
	// Everything else stays hardened.
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteStrictMode, c.SameSite)

	// And the default keeps Secure on — proven again here for contrast.
	rec2 := httptest.NewRecorder()
	SetSessionCookie(rec2, sampleIssued(), CookieConfig{})
	require.True(t, findCookie(t, rec2, sessionCookieName).Secure)
}
