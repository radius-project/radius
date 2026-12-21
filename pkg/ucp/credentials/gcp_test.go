package credentials

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"

	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/stretchr/testify/require"
)

func TestGCPCredentialValidatesFederatedSource(t *testing.T) {
	config := `{
		"type":"external_account",
		"audience":"//iam.googleapis.com/projects/123/locations/global/workloadIdentityPools/demo/providers/demo",
		"subject_token_type":"urn:ietf:params:oauth:token-type:jwt",
		"token_url":"https://sts.googleapis.com/v1/token",
		"credential_source":{"file":"/var/run/secrets/radius/gcp/token"}
	}`
	for _, entry := range []struct {
		name string
		data string
		ok   bool
	}{
		{"fixed file and endpoint", config, true},
		{"other token endpoint", strings.Replace(config, GCPSTSEndpoint, "https://example.invalid/token", 1), false},
		{"other token file", strings.Replace(config, GCPProjectedTokenFile, "/other/file", 1), false},
	} {
		t.Run(entry.name, func(t *testing.T) {
			c := GCPCredential{Kind: ucpapi.GcpCredentialKindWorkloadIdentityFederation, Config: json.RawMessage(entry.data)}
			source, err := c.TokenSource(t.Context(), GCPProjectedTokenFile)
			if entry.ok {
				require.NoError(t, err)
				require.NotNil(t, source)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGCPCredentialValidatesServiceAccountKey(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	config := map[string]string{
		"type":         "service_account",
		"client_email": "demo@demo.iam.gserviceaccount.com",
		"private_key":  string(encoded),
		"token_uri":    gcpOAuthURL,
	}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	c := GCPCredential{Kind: ucpapi.GcpCredentialKindServiceAccountKey, Config: data}
	source, err := c.TokenSource(t.Context(), "")
	require.NoError(t, err)
	require.NotNil(t, source)

	config["private_key"] = "not a key"
	c.Config, err = json.Marshal(config)
	require.NoError(t, err)
	_, err = c.TokenSource(t.Context(), "")
	require.Error(t, err)
}
