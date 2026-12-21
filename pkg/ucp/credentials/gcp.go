package credentials

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"

	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/oauth2/google/externalaccount"
)

const (
	// GCPProjectedTokenFile is the operator-managed source for GCP federation.
	GCPProjectedTokenFile = "/var/run/secrets/radius/gcp/token"
	// GCPSubjectTokenType is the JWT subject token accepted from Kubernetes.
	GCPSubjectTokenType = "urn:ietf:params:oauth:token-type:jwt"
	// GCPSTSEndpoint is the fixed token exchange endpoint for federation.
	GCPSTSEndpoint = "https://sts.googleapis.com/v1/token"
	gcpOAuthURL    = "https://oauth2.googleapis.com/token"
	gcpScope       = "https://www.googleapis.com/auth/cloud-platform"
)

var (
	gcpAudience         = regexp.MustCompile(`^//iam\.googleapis\.com/projects/[0-9]+/locations/global/workloadIdentityPools/[a-z0-9-]+/providers/[a-z0-9-]+$`)
	gcpAccount          = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*@[a-z0-9][a-z0-9.-]*\.gserviceaccount\.com$`)
	gcpImpersonationURL = regexp.MustCompile(
		`^https://iamcredentials\.googleapis\.com/v1/projects/-/serviceAccounts/[a-z0-9][a-z0-9._-]*@[a-z0-9][a-z0-9.-]*\.gserviceaccount\.com:generateAccessToken$`)
)

// GCPCredential is stored only in UCP's secret store.
type GCPCredential struct {
	Kind   ucpapi.GcpCredentialKind `json:"kind"`
	Config json.RawMessage          `json:"config"`
}

// TokenSource validates the credential and returns a lazily evaluated source.
// projectedTokenFile is trusted operator configuration, not request data.
func (c GCPCredential) TokenSource(ctx context.Context, projectedTokenFile string) (oauth2.TokenSource, error) {
	switch c.Kind {
	case ucpapi.GcpCredentialKindWorkloadIdentityFederation:
		var config struct {
			Type           string `json:"type"`
			Audience       string `json:"audience"`
			TokenURL       string `json:"token_url"`
			SubjectToken   string `json:"subject_token_type"`
			ImpersonateURL string `json:"service_account_impersonation_url"`
			Source         struct {
				File   string `json:"file"`
				Format struct {
					Type string `json:"type"`
				} `json:"format"`
			} `json:"credential_source"`
		}
		if err := json.Unmarshal(c.Config, &config); err != nil || config.Type != "external_account" ||
			!gcpAudience.MatchString(config.Audience) || config.TokenURL != GCPSTSEndpoint ||
			config.SubjectToken != GCPSubjectTokenType || projectedTokenFile == "" ||
			config.Source.File != projectedTokenFile || (config.Source.Format.Type != "" && config.Source.Format.Type != "text") ||
			(config.ImpersonateURL != "" && !gcpImpersonationURL.MatchString(config.ImpersonateURL)) {
			return nil, errors.New("invalid GCP federation config: use a workload identity provider and the Radius projected token file")
		}
		return externalaccount.NewTokenSource(ctx, externalaccount.Config{
			Audience:                       config.Audience,
			TokenURL:                       GCPSTSEndpoint,
			SubjectTokenType:               GCPSubjectTokenType,
			ServiceAccountImpersonationURL: config.ImpersonateURL,
			CredentialSource:               &externalaccount.CredentialSource{File: projectedTokenFile},
			Scopes:                         []string{gcpScope},
		})
	case ucpapi.GcpCredentialKindServiceAccountKey:
		config, err := google.JWTConfigFromJSON(c.Config, gcpScope)
		if err != nil || config.TokenURL != gcpOAuthURL || !gcpAccount.MatchString(config.Email) || !validPrivateKey(config.PrivateKey) {
			return nil, errors.New("invalid GCP service account key or token endpoint")
		}
		return config.TokenSource(ctx), nil
	default:
		return nil, errors.New("unsupported GCP credential kind")
	}
}

func validPrivateKey(key []byte) bool {
	block, _ := pem.Decode(key)
	if block == nil {
		return false
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err == nil {
		_, ok := parsed.(*rsa.PrivateKey)
		return ok
	}
	_, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	return err == nil
}
