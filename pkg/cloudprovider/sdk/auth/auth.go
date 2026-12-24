/*
Copyright 2026 The Radius Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package auth holds the provider SDK's auth building blocks, which turn the credential UCP sends on a call into a
// bearer token, as the manifest's credential kinds configure them:
//
//   - jwtBearer: a service account key signs a JWT, which the cloud's token endpoint exchanges for an access token
//     (RFC 7523), as GCP and STACKIT do.
//   - staticToken: the credential's token field is the token.
//
// A provider with no credential from UCP uses its ambient token, such as a fake's, when it has one.
package auth

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/radius-project/radius/pkg/cloudprovider/manifest"
	"github.com/radius-project/radius/pkg/cloudprovider/protocol"
)

type credentialKey struct{}

// WithCredential returns a context that carries the credential of a call.
func WithCredential(ctx context.Context, credential *protocol.Credential) context.Context {
	return context.WithValue(ctx, credentialKey{}, credential)
}

// CredentialFrom returns the credential of a call, or nil.
func CredentialFrom(ctx context.Context) *protocol.Credential {
	credential, _ := ctx.Value(credentialKey{}).(*protocol.Credential)
	return credential
}

// Tokens returns bearer tokens for the credential in a call's context, caching each until shortly before it expires.
type Tokens struct {
	// Manifest says how each credential kind becomes a token.
	Manifest *manifest.Manifest

	// Ambient, when set, is the token of a call with no credential, such as a fake's.
	Ambient string

	// TokenURL, when set, replaces every jwtBearer token URL, such as a fake's token endpoint.
	TokenURL string

	// HTTP sends token requests. nil means a client with a 30-second timeout.
	HTTP *http.Client

	mu    sync.Mutex
	cache map[[32]byte]cached
}

type cached struct {
	token   string
	expires time.Time
}

// Token returns the token of the call's credential.
func (t *Tokens) Token(ctx context.Context) (string, error) {
	credential := CredentialFrom(ctx)
	if credential == nil {
		if t.Ambient != "" {
			return t.Ambient, nil
		}
		return "", errors.New("no credential is registered for the cloud: register one with rad cloud credential register")
	}
	kind := t.Manifest.Credential(credential.Kind)
	if kind == nil {
		return "", fmt.Errorf("the credential kind %q is not one of %s", credential.Kind, strings.Join(t.Manifest.CredentialKinds(), ", "))
	}
	switch kind.Auth {
	case "staticToken":
		if credential.Data["token"] == "" {
			return "", errors.New("the credential has no token")
		}
		return credential.Data["token"], nil
	case "jwtBearer":
		return t.jwtBearer(ctx, kind.JWTBearer, credential)
	}
	return "", fmt.Errorf("the credential kind %q has the unknown auth block %q", kind.Kind, kind.Auth)
}

func (t *Tokens) jwtBearer(ctx context.Context, config *manifest.JWTBearer, credential *protocol.Credential) (string, error) {
	keyDocument := credential.Data[config.KeyField]
	if keyDocument == "" {
		return "", fmt.Errorf("the credential has no %s", config.KeyField)
	}
	cacheKey := sha256.Sum256([]byte(credential.Kind + "\x00" + keyDocument))
	t.mu.Lock()
	if c, ok := t.cache[cacheKey]; ok && time.Now().Before(c.expires) {
		t.mu.Unlock()
		return c.token, nil
	}
	t.mu.Unlock()

	document := map[string]any{}
	if err := json.Unmarshal([]byte(keyDocument), &document); err != nil {
		return "", fmt.Errorf("the credential's %s is not a JSON key: %w", config.KeyField, err)
	}
	privateKey, err := parsePrivateKey(fill(config.PrivateKey, document))
	if err != nil {
		return "", err
	}
	now := time.Now()
	claims := jwt.MapClaims{"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(), "jti": uuid.NewString()}
	for k, v := range config.Claims {
		claims[k] = fill(v, document)
	}
	var method jwt.SigningMethod = jwt.SigningMethodRS256
	if config.Algorithm == "RS512" {
		method = jwt.SigningMethodRS512
	}
	token := jwt.NewWithClaims(method, claims)
	if config.KeyID != "" {
		token.Header["kid"] = fill(config.KeyID, document)
	}
	assertion, err := token.SignedString(privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign the token request: %w", err)
	}

	tokenURL := t.TokenURL
	if tokenURL == "" {
		tokenURL = fill(config.TokenURL, document)
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := t.HTTP
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("the token endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	parsed := struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}{}
	if err := json.Unmarshal(data, &parsed); err != nil || parsed.AccessToken == "" {
		return "", fmt.Errorf("the token endpoint returned no access_token")
	}
	lifetime := time.Duration(parsed.ExpiresIn) * time.Second
	if lifetime <= 0 {
		lifetime = 10 * time.Minute
	}
	t.mu.Lock()
	if t.cache == nil {
		t.cache = map[[32]byte]cached{}
	}
	t.cache[cacheKey] = cached{token: parsed.AccessToken, expires: now.Add(lifetime * 9 / 10)}
	t.mu.Unlock()
	return parsed.AccessToken, nil
}

var placeholder = regexp.MustCompile(`\{([A-Za-z0-9_.]+)\}`)

// fill replaces each {path} in template with the string at the dotted path of document.
func fill(template string, document map[string]any) string {
	return placeholder.ReplaceAllStringFunc(template, func(match string) string {
		var current any = document
		for _, part := range strings.Split(match[1:len(match)-1], ".") {
			m, ok := current.(map[string]any)
			if !ok {
				return ""
			}
			current = m[part]
		}
		s, _ := current.(string)
		return s
	})
}

func parsePrivateKey(data string) (any, error) {
	block, _ := pem.Decode([]byte(data))
	if block == nil {
		return nil, errors.New("the credential's private key is not PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	return nil, errors.New("the credential's private key is not an RSA key in PKCS #8 or PKCS #1")
}
