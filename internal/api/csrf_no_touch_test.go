package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCSRF_UsesPeekNoExtraTouch proves GET /api/v1/auth/csrf returns the session
// csrf token WITHOUT the handler itself sliding the idle window (WR-06). The
// fake session store counts Touch calls; a csrf fetch must incur exactly ONE
// Touch (the DualMiddleware validate on the request) and NOT a second one from
// the handler's own read, which now uses the side-effect-free Peek.
func TestCSRF_UsesPeekNoExtraTouch(t *testing.T) {
	env := newAuthEnv(t)
	ctx := context.Background()

	login := postJSON(t, env.handler, "/api/v1/auth/login", loginBody{
		Email: env.adminA.Email, Password: "correct horse",
	})
	require.Equal(t, http.StatusOK, login.Code, login.Body.String())

	var sessionCookie *http.Cookie
	for _, c := range login.Result().Cookies() {
		if c.Name == "lethe_session" {
			sessionCookie = c
		}
	}
	require.NotNil(t, sessionCookie)

	env.store.touches = 0 // reset after login

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/csrf", nil)
	req.AddCookie(sessionCookie)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var body struct {
		CSRFToken string `json:"csrf_token"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.NotEmpty(t, body.CSRFToken, "csrf endpoint must still return the token")

	// Exactly one Touch: the middleware's validate. The handler's csrf read is
	// Peek (no touch). If the handler still called Validate, this would be 2.
	assert.Equal(t, 1, env.store.touches,
		"GET /auth/csrf must Touch the session at most once (middleware), never a second time from the handler read (WR-06)")

	_ = ctx
}
