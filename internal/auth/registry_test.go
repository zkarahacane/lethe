package auth

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/zkarahacane/lethe/internal/tenancy"
)

// nopVerifier is a do-nothing CredentialVerifier sufficient for registry
// dispatch tests (which never authenticate — they only construct providers).
type nopVerifier struct{}

func (nopVerifier) GetByEmail(_ context.Context, _ string) (*tenancy.User, bool, error) {
	return nil, false, nil
}

func (nopVerifier) GetPasswordHash(_ context.Context, _ string) (string, bool, error) {
	return "", false, nil
}

func TestProviderFromConfig_DefaultsToLocalPassword(t *testing.T) {
	params := DefaultArgon2Params()
	for _, name := range []string{"", ProviderLocalPassword} {
		t.Run("name="+name, func(t *testing.T) {
			p, err := ProviderFromConfig(name, nopVerifier{}, params)
			require.NoError(t, err)
			require.NotNil(t, p)
			assert.Equal(t, ProviderLocalPassword, p.Name())
			assert.True(t, p.SupportsPasswordLogin(),
				"the local-password provider must report password-login support so the console renders the form")
			_, isLocal := p.(*LocalPasswordProvider)
			assert.True(t, isLocal, "default/blank/local-password must yield *LocalPasswordProvider")
		})
	}
}

func TestProviderFromConfig_EnterpriseProvidersRecognizedNotBuilt(t *testing.T) {
	params := DefaultArgon2Params()
	for _, name := range []string{ProviderOIDC, ProviderLDAP} {
		t.Run("name="+name, func(t *testing.T) {
			p, err := ProviderFromConfig(name, nopVerifier{}, params)
			assert.Nil(t, p, "no provider is constructed for an enterprise name")
			require.Error(t, err)
			msg := err.Error()
			// The error must name it as an enterprise/not-built provider AND quote
			// the name — a precise, actionable message for the operator.
			assert.Contains(t, msg, "enterprise")
			assert.Contains(t, msg, "not built")
			assert.Contains(t, msg, name)
			// It must NOT read as an "unknown provider" — the name IS recognized.
			assert.NotContains(t, strings.ToLower(msg), "unknown")
		})
	}
}

func TestProviderFromConfig_UnknownProvider(t *testing.T) {
	p, err := ProviderFromConfig("garbage", nopVerifier{}, DefaultArgon2Params())
	assert.Nil(t, p)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "unknown auth provider")
	assert.Contains(t, msg, "garbage")
	// An unknown name must NOT be misreported as a recognized-but-not-built one.
	assert.NotContains(t, msg, "enterprise")
}
