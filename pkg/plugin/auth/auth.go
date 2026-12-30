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

// Package auth holds the auth blocks a plugin's cloud.yaml chooses from, which turn the credential registered for a
// plane into the header a call to the cloud sends. UCP runs them, so a plugin gets the header, never the stored
// credential:
//
//   - jwtBearer: a service account key signs a JWT, which the cloud's token endpoint exchanges for a short-lived
//     access token (RFC 7523), as GCP does. The header is Authorization: Bearer <token>.
//   - staticToken: the credential's token field is the bearer token.
//   - apiKey: the credential's key goes in a header the cloud names, such as X-Auth-Token. The key is long-lived, so
//     the plugin gets the key itself.
//
// A call with no credential uses the ambient token, such as a fake's, when there is one.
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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// Credential is one credential kind a cloud accepts.
type Credential struct {
	// Kind is the credential kind, such as serviceAccountKey.
	Kind string `json:"kind"`

	// Description says what the credential holds.
	Description string `json:"description,omitempty"`

	// Fields are the credential's fields, such as key.
	Fields []string `json:"fields"`

	// Auth is the block that turns the credential into a header: jwtBearer, staticToken, or apiKey.
	Auth string `json:"auth"`

	// JWTBearer configures the jwtBearer block.
	JWTBearer *JWTBearer `json:"jwtBearer,omitempty"`

	// APIKey configures the apiKey block.
	APIKey *APIKey `json:"apiKey,omitempty"`

	// Send are fields of the credential that Radius sends the plugin with each call, besides the header, for an API
	// that signs each request with them, such as an access key and a secret key. Only these fields leave Radius, and
	// the plugin keeps them out of logs, errors, and the steps Radius saves.
	Send []string `json:"send,omitempty"`

	// NotSecret are fields that aren't secret, such as an access key ID. Every other field is secret: a form masks it,
	// and a workflow keeps it in a secret. The field that holds the key or token can't be one.
	NotSecret []string `json:"notSecret,omitempty"`
}

// keyField returns the field whose value is the key or token itself, or "" for an auth block with none.
func (c *Credential) keyField() string {
	switch {
	case c.Auth == "staticToken":
		return "token"
	case c.Auth == "apiKey" && c.APIKey != nil && c.APIKey.Field != "":
		return c.APIKey.Field
	case c.Auth == "jwtBearer" && c.JWTBearer != nil && c.JWTBearer.KeyField != "":
		return c.JWTBearer.KeyField
	case c.Auth == "apiKey" || c.Auth == "jwtBearer":
		return "key"
	}
	return ""
}

// Secret returns the kind's fields that are secret, in order.
func (c *Credential) Secret() []string {
	out := []string{}
	for _, field := range c.Fields {
		if !slices.Contains(c.NotSecret, field) {
			out = append(out, field)
		}
	}
	return out
}

// APIKey sends a key in a header, as OpenAPI's apiKey security scheme describes.
type APIKey struct {
	// Header is the header's name, such as X-Auth-Token.
	Header string `json:"header"`

	// Field is the credential field that holds the key. Default key.
	Field string `json:"field,omitempty"`
}

// HeaderBearer is the header of bearer tokens.
const HeaderBearer = "Authorization"

// JWTBearer is the OAuth 2.0 JWT bearer grant (RFC 7523) with a service account key, as GCP uses it. The key field
// holds a JSON document. Values are templates with {path} for a value of the document, such as {client_email}.
type JWTBearer struct {
	// KeyField is the credential field that holds the key document. Default key.
	KeyField string `json:"keyField,omitempty"`

	// TokenURL is the token endpoint, such as {token_uri}.
	TokenURL string `json:"tokenURL"`

	// PrivateKey is the template of the PEM private key, such as {private_key}.
	PrivateKey string `json:"privateKey"`

	// KeyID is the template of the key ID, sent as the JWT's kid header.
	KeyID string `json:"keyID,omitempty"`

	// Claims are the JWT's claims, such as iss and aud. iat, exp, and jti are added.
	Claims map[string]string `json:"claims"`

	// Algorithm is the JWT's signing algorithm: RS256 (the default) or RS512.
	Algorithm string `json:"algorithm,omitempty"`
}

// Validate checks the credential kind.
func (c *Credential) Validate() error {
	if c.Kind == "" {
		return errors.New("a credential needs a kind")
	}
	switch c.Auth {
	case "jwtBearer":
		if c.JWTBearer == nil || c.JWTBearer.TokenURL == "" || c.JWTBearer.PrivateKey == "" {
			return fmt.Errorf("the credential %s needs jwtBearer.tokenURL and jwtBearer.privateKey", c.Kind)
		}
		switch c.JWTBearer.Algorithm {
		case "", "RS256", "RS512":
		default:
			return fmt.Errorf("the credential %s has the unknown algorithm %q: use RS256 or RS512", c.Kind, c.JWTBearer.Algorithm)
		}
	case "staticToken":
	case "apiKey":
		if c.APIKey == nil || c.APIKey.Header == "" {
			return fmt.Errorf("the credential %s needs apiKey.header", c.Kind)
		}
	default:
		return fmt.Errorf("the credential %s has the unknown auth block %q: use jwtBearer, staticToken, or apiKey", c.Kind, c.Auth)
	}
	for _, field := range c.Send {
		if len(c.Fields) > 0 && !slices.Contains(c.Fields, field) {
			return fmt.Errorf("the credential %s sends the field %s, which isn't one of its fields %s", c.Kind, field, strings.Join(c.Fields, ", "))
		}
	}
	for _, field := range c.NotSecret {
		if !slices.Contains(c.Fields, field) {
			return fmt.Errorf("the credential %s lists %s in notSecret, which isn't one of its fields %s", c.Kind, field, strings.Join(c.Fields, ", "))
		}
		if field == c.keyField() {
			return fmt.Errorf("the credential %s lists %s in notSecret, but it holds the key", c.Kind, field)
		}
	}
	return nil
}

// Missing returns the fields of the kind that a credential's data doesn't have, or doesn't fill in.
func (c *Credential) Missing(data map[string]string) []string {
	out := []string{}
	for _, field := range c.Fields {
		if data[field] == "" {
			out = append(out, field)
		}
	}
	return out
}

// Stored is a credential registered for a plane: its kind and its fields' values. UCP keeps it in its secret store.
type Stored struct {
	Kind string            `json:"kind"`
	Data map[string]string `json:"data,omitempty"`
}

type credentialKey struct{}

// WithCredential returns a context that carries the credential of a call.
func WithCredential(ctx context.Context, credential *Stored) context.Context {
	return context.WithValue(ctx, credentialKey{}, credential)
}

// CredentialFrom returns the credential of a call, or nil.
func CredentialFrom(ctx context.Context) *Stored {
	credential, _ := ctx.Value(credentialKey{}).(*Stored)
	return credential
}

// Tokens returns bearer tokens for the credential in a call's context, caching each until shortly before it expires.
type Tokens struct {
	// Credentials say how each credential kind becomes a token.
	Credentials []Credential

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

// Token returns the bearer token of the call's credential.
func (t *Tokens) Token(ctx context.Context) (string, error) {
	header, value, err := t.Header(ctx)
	if err != nil {
		return "", err
	}
	if header != HeaderBearer {
		return "", fmt.Errorf("the credential goes in the %s header, not as a bearer token", header)
	}
	return value, nil
}

// kindOf returns the credential kind of a registered credential.
func (t *Tokens) kindOf(credential *Stored) (*Credential, error) {
	kinds := []string{}
	for i := range t.Credentials {
		kinds = append(kinds, t.Credentials[i].Kind)
		if strings.EqualFold(t.Credentials[i].Kind, credential.Kind) {
			return &t.Credentials[i], nil
		}
	}
	return nil, fmt.Errorf("the credential kind %q is not one of %s", credential.Kind, strings.Join(kinds, ", "))
}

// Sent returns the fields of the call's credential that its kind sends the plugin (Credential.Send), or nil. With no
// credential and an ambient token, as in tests, each field of the first kind that sends some is that token.
func (t *Tokens) Sent(ctx context.Context) (map[string]string, error) {
	credential := CredentialFrom(ctx)
	if credential == nil {
		if t.Ambient == "" {
			return nil, nil
		}
		for _, kind := range t.Credentials {
			if len(kind.Send) > 0 {
				out := map[string]string{}
				for _, field := range kind.Send {
					out[field] = t.Ambient
				}
				return out, nil
			}
		}
		return nil, nil
	}
	kind, err := t.kindOf(credential)
	if err != nil || len(kind.Send) == 0 {
		return nil, err
	}
	out := map[string]string{}
	for _, field := range kind.Send {
		if credential.Data[field] == "" {
			return nil, fmt.Errorf("the credential has no %s", field)
		}
		out[field] = credential.Data[field]
	}
	return out, nil
}

// Header returns the header a call to the cloud sends for the call's credential: its name, such as Authorization,
// and the token or key without a Bearer prefix.
func (t *Tokens) Header(ctx context.Context) (string, string, error) {
	credential := CredentialFrom(ctx)
	if credential == nil {
		if t.Ambient != "" {
			return HeaderBearer, t.Ambient, nil
		}
		return "", "", errors.New("no credential is registered for the cloud: register one with rad credential register cloud")
	}
	kind, err := t.kindOf(credential)
	if err != nil {
		return "", "", err
	}
	switch kind.Auth {
	case "staticToken":
		if credential.Data["token"] == "" {
			return "", "", errors.New("the credential has no token")
		}
		return HeaderBearer, credential.Data["token"], nil
	case "apiKey":
		field := kind.APIKey.Field
		if field == "" {
			field = "key"
		}
		if credential.Data[field] == "" {
			return "", "", fmt.Errorf("the credential has no %s", field)
		}
		return kind.APIKey.Header, credential.Data[field], nil
	case "jwtBearer":
		token, err := t.jwtBearer(ctx, kind.JWTBearer, credential)
		return HeaderBearer, token, err
	}
	return "", "", fmt.Errorf("the credential kind %q has the unknown auth block %q", kind.Kind, kind.Auth)
}

func (t *Tokens) jwtBearer(ctx context.Context, config *JWTBearer, credential *Stored) (string, error) {
	keyField := config.KeyField
	if keyField == "" {
		keyField = "key"
	}
	keyDocument := credential.Data[keyField]
	if keyDocument == "" {
		return "", fmt.Errorf("the credential has no %s", keyField)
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
		return "", fmt.Errorf("the credential's %s is not a JSON key: %w", keyField, err)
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
