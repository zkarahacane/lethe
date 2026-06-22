package auth

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func basic(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func TestExtractToken(t *testing.T) {
	const tok = "lethe_abc123def456"

	tests := []struct {
		name    string
		authHdr string
		wantRaw string
		wantOK  bool
	}{
		{
			name:    "basic password field holds token",
			authHdr: basic("git", tok),
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "basic empty username, token in password",
			authHdr: basic("", tok),
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "basic username field holds token, empty password",
			authHdr: basic(tok, ""),
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "basic password preferred over username when both token-shaped",
			authHdr: basic("lethe_username_one", "lethe_password_two"),
			wantRaw: "lethe_password_two",
			wantOK:  true,
		},
		{
			name:    "bearer scheme",
			authHdr: "Bearer " + tok,
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "bearer scheme lowercase",
			authHdr: "bearer " + tok,
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "token scheme",
			authHdr: "token " + tok,
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "token scheme uppercase",
			authHdr: "TOKEN " + tok,
			wantRaw: tok,
			wantOK:  true,
		},
		{
			name:    "no authorization header",
			authHdr: "",
			wantOK:  false,
		},
		{
			name:    "basic with non-token credentials",
			authHdr: basic("alice", "hunter2"),
			wantOK:  false,
		},
		{
			name:    "bearer with non-token value",
			authHdr: "Bearer not-a-lethe-token",
			wantOK:  false,
		},
		{
			name:    "unknown scheme with token-shaped value",
			authHdr: "Negotiate " + tok,
			wantOK:  false,
		},
		{
			name:    "scheme without value",
			authHdr: "Bearer",
			wantOK:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if tc.authHdr != "" {
				req.Header.Set("Authorization", tc.authHdr)
			}
			raw, ok := extractToken(req)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantRaw, raw)
			} else {
				assert.Empty(t, raw)
			}
		})
	}
}
