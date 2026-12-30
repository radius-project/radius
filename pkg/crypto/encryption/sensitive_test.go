/*
Copyright 2023 The Radius Authors.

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

package encryption

import (
	"fmt"
	"testing"

	"github.com/radius-project/radius/pkg/schema"
	"github.com/stretchr/testify/require"
)

const (
	// testResourceID is a sample resource ID used for testing associated data
	testResourceID = "/planes/radius/local/resourceGroups/test/providers/Test.Resource/testResources/myResource"
)

func TestRedactEncryptedValues(t *testing.T) {
	data := func() map[string]any {
		return map[string]any{
			"password":    "p@ss",
			"credentials": map[string]any{"user": "admin", "token": "t0ken"},
			"entries":     []any{map[string]any{"name": "first", "value": "v@lue"}},
			"empty":       "",
			"none":        nil,
			// The user's own objects, in fields that aren't sensitive.
			"envelope":      map[string]any{"encrypted": "abc", "nonce": "def"},
			"otherEnvelope": map[string]any{"encrypted": "abc", "nonce": "def", "ad": "ghi", "version": 1},
			"textVersion":   map[string]any{"encrypted": "abc", "nonce": "MTIzNDU2Nzg5MDEy", "ad": "ghi", "version": "v1"},
			"connections":   map[string]any{"encrypted": map[string]any{}, "nonce": map[string]any{}, "ad": map[string]any{}, "version": map[string]any{}},
		}
	}
	want := data()
	want["password"] = nil
	want["credentials"].(map[string]any)["token"] = nil
	want["entries"].([]any)[0].(map[string]any)["value"] = nil

	key, err := GenerateKey()
	require.NoError(t, err)
	// Version 0 is left out of the stored value.
	for _, version := range []int{0, 1} {
		t.Run(fmt.Sprintf("key version %d", version), func(t *testing.T) {
			provider, err := NewInMemoryKeyProviderWithVersions(map[int][]byte{version: key}, version)
			require.NoError(t, err)
			handler, err := NewSensitiveDataHandlerFromProvider(t.Context(), provider)
			require.NoError(t, err)
			encrypted := data()
			require.NoError(t, handler.EncryptSensitiveFields(encrypted, []string{"password", "credentials.token", "entries[*].value", "empty", "none"}, testResourceID))

			RedactEncryptedValues(encrypted)
			require.Equal(t, want, encrypted)
		})
	}

	require.NotPanics(t, func() { RedactEncryptedValues(nil) })
}

func TestSensitiveDataHandler_EncryptDecrypt_LiteralFieldPaths(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)
	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	for _, container := range []string{"object", "array", "map"} {
		t.Run(container, func(t *testing.T) {
			fields := map[string]any{
				"api.key":      "secret",
				"items[*]":     "wildcard-secret",
				"items[0]":     "index-secret",
				`back\slash`:   "slash-secret",
				`trailing\`:    "trailing-secret",
				`mixed\.key[]`: "mixed-secret",
				"typed.secret": map[string]any{"count": int64(7)},
				"api":          map[string]any{"key": "public"},
				"items":        []any{"public"},
			}
			properties := map[string]any{}
			for name := range fields {
				if name != "api" && name != "items" {
					properties[name] = map[string]any{
						"x-radius-sensitive": true,
						"type":               "string",
					}
				}
			}
			properties["typed.secret"] = map[string]any{
				"x-radius-sensitive": true,
				"type":               "object",
				"properties": map[string]any{
					"count": map[string]any{"type": "integer"},
				},
			}
			fieldSchema := map[string]any{"type": "object", "properties": properties}
			var value any = fields
			switch container {
			case "array":
				value = []any{fields}
				fieldSchema = map[string]any{"type": "array", "items": fieldSchema}
			case "map":
				value = map[string]any{"entry.with[syntax]": fields}
				fieldSchema = map[string]any{"type": "object", "additionalProperties": fieldSchema}
			}
			resourceSchema := map[string]any{
				"properties": map[string]any{"config.name": fieldSchema},
			}
			data := map[string]any{"config.name": value}
			paths := schema.ExtractSensitiveFieldPaths(resourceSchema, "")
			require.Len(t, paths, 7)
			require.NoError(t, handler.EncryptSensitiveFields(data, paths, testResourceID))
			for name := range properties {
				encrypted, ok := fields[name].(map[string]any)
				require.True(t, ok, "field %q must be encrypted", name)
				require.NotEmpty(t, encrypted["encrypted"], name)
				require.NotEmpty(t, encrypted["nonce"], name)
			}
			require.Equal(t, map[string]any{"key": "public"}, fields["api"])
			require.Equal(t, []any{"public"}, fields["items"])

			require.NoError(t, handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, paths, testResourceID, resourceSchema))
			require.Equal(t, "secret", fields["api.key"])
			require.Equal(t, "wildcard-secret", fields["items[*]"])
			require.Equal(t, "index-secret", fields["items[0]"])
			require.Equal(t, "slash-secret", fields[`back\slash`])
			require.Equal(t, "trailing-secret", fields[`trailing\`])
			require.Equal(t, "mixed-secret", fields[`mixed\.key[]`])
			require.Equal(t, map[string]any{"count": int64(7)}, fields["typed.secret"])

			schema.RedactFields(data, paths)
			for name := range properties {
				require.Nil(t, fields[name], name)
			}
			require.Equal(t, map[string]any{"key": "public"}, fields["api"])
			require.Equal(t, []any{"public"}, fields["items"])
		})
	}
}

func TestSensitiveDataHandler_EncryptDecrypt_SimpleField(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"username": "admin",
		"password": "super-secret-password",
	}

	// Encrypt
	err = handler.EncryptSensitiveFields(data, []string{"password"}, testResourceID)
	require.NoError(t, err)

	// Verify password is encrypted
	password := data["password"]
	encMap, ok := password.(map[string]any)
	require.True(t, ok, "password should be encrypted map")
	require.NotEmpty(t, encMap["encrypted"])
	require.NotEmpty(t, encMap["nonce"])

	// Username should be unchanged
	require.Equal(t, "admin", data["username"])

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"password"}, testResourceID)
	require.NoError(t, err)

	// Verify password is decrypted
	require.Equal(t, "super-secret-password", data["password"])
	require.Equal(t, "admin", data["username"])
}

func TestSensitiveDataHandler_EncryptDecrypt_EmptyFieldNames(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)
	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)
	for _, container := range []string{"object", "array", "map"} {
		t.Run(container, func(t *testing.T) {
			secret := map[string]any{"password": "secret"}
			empty := map[string]any{"": secret, "password": "public"}
			fieldSchema := map[string]any{"properties": map[string]any{
				"": map[string]any{"properties": map[string]any{
					"password": map[string]any{"type": "string", "x-radius-sensitive": true},
				}},
			}}
			var value any = empty
			switch container {
			case "array":
				value = []any{empty}
				fieldSchema = map[string]any{"items": fieldSchema}
			case "map":
				value = map[string]any{"": empty}
				fieldSchema = map[string]any{"additionalProperties": fieldSchema}
			}
			resourceSchema := map[string]any{"properties": map[string]any{
				"":       map[string]any{"type": "string", "x-radius-sensitive": true},
				"config": fieldSchema,
			}}
			data := map[string]any{"": "root-secret", "config": value}
			paths := schema.ExtractSensitiveFieldPaths(resourceSchema, "")
			require.Len(t, paths, 2)
			require.NoError(t, handler.EncryptSensitiveFields(data, paths, testResourceID))
			require.IsType(t, map[string]any{}, data[""])
			require.IsType(t, map[string]any{}, secret["password"])
			require.Equal(t, "public", empty["password"])
			require.NoError(t, handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, paths, testResourceID, resourceSchema))
			require.Equal(t, "root-secret", data[""])
			require.Equal(t, "secret", secret["password"])
			schema.RedactFields(data, paths)
			require.Nil(t, data[""])
			require.Nil(t, secret["password"])
			require.Equal(t, "public", empty["password"])
		})
	}
}

func TestSensitiveDataHandler_DecryptLegacyFieldPaths(t *testing.T) {
	oldKey, err := GenerateKey()
	require.NoError(t, err)
	currentKey, err := GenerateKey()
	require.NoError(t, err)
	oldEncryptor, err := NewEncryptorWithVersion(oldKey, 1)
	require.NoError(t, err)
	oldHandler := NewSensitiveDataHandler(oldEncryptor)
	provider, err := NewInMemoryKeyProviderWithVersions(map[int][]byte{1: oldKey, 2: currentKey}, 2)
	require.NoError(t, err)
	handler, err := NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	for _, container := range []string{"object", "array", "map"} {
		for _, withSchema := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/schema=%t", container, withSchema), func(t *testing.T) {
				fields := map[string]any{}
				properties := map[string]any{}
				for _, name := range []string{`back\slash`, `trailing\`, "close]", `mixed\]`} {
					oldPath := `config\name]`
					if container != "object" {
						oldPath += "[*]"
					}
					oldPath += "." + name
					// Before path escaping, the raw property names formed the authenticated path.
					fields[name], err = oldHandler.encryptValue("legacy-secret", []byte(testResourceID+":"+oldPath))
					require.NoError(t, err)
					properties[name] = map[string]any{"type": "string", "x-radius-sensitive": true}
				}
				fieldSchema := map[string]any{"type": "object", "properties": properties}
				var value any = fields
				switch container {
				case "array":
					value = []any{fields}
					fieldSchema = map[string]any{"type": "array", "items": fieldSchema}
				case "map":
					value = map[string]any{"entry": fields}
					fieldSchema = map[string]any{"type": "object", "additionalProperties": fieldSchema}
				}
				resourceSchema := map[string]any{"properties": map[string]any{`config\name]`: fieldSchema}}
				data := map[string]any{`config\name]`: value}
				paths := schema.ExtractSensitiveFieldPaths(resourceSchema, "")
				if withSchema {
					err = handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, paths, testResourceID, resourceSchema)
				} else {
					err = handler.DecryptSensitiveFields(t.Context(), data, paths, testResourceID)
				}
				require.NoError(t, err)
				for name := range properties {
					require.Equal(t, "legacy-secret", fields[name], name)
				}
			})
		}
	}
}

func TestSensitiveDataHandler_DecryptLegacyFieldPaths_Binding(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)
	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	for _, tc := range []struct {
		name        string
		field       string
		oldPath     string
		resourceID  string
		modernField string
		tamper      bool
	}{
		{name: "other resource", field: `back\slash`, oldPath: `back\slash`, resourceID: testResourceID + "-other"},
		{name: "other field", field: `back\slash`, oldPath: `other\field`, resourceID: testResourceID},
		{name: "literal dot", field: "api.key", oldPath: "api.key", resourceID: testResourceID},
		{name: "literal wildcard", field: "items[*]", oldPath: "items[*]", resourceID: testResourceID},
		{name: "literal index", field: "items[0]", oldPath: "items[0]", resourceID: testResourceID},
		{name: "empty name versus zero", field: "", oldPath: "0", resourceID: testResourceID},
		{name: "empty name versus literal marker", field: "", modernField: `\0`},
		{name: "mixed dot and backslash", field: `api.key\name`, oldPath: `api.key\name`, resourceID: testResourceID},
		{name: "tampered ciphertext", field: `back\slash`, oldPath: `back\slash`, resourceID: testResourceID, tamper: true},
		{name: "modern versus legacy backslash", field: `back\\slash`, modernField: `back\slash`},
		{name: "modern versus legacy bracket", field: `close\]`, modernField: "close]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var encrypted any
			if tc.modernField != "" {
				source := map[string]any{tc.modernField: "secret"}
				sourceSchema := map[string]any{"properties": map[string]any{
					tc.modernField: map[string]any{"x-radius-sensitive": true},
				}}
				require.NoError(t, handler.EncryptSensitiveFields(source, schema.ExtractSensitiveFieldPaths(sourceSchema, ""), testResourceID))
				encrypted = source[tc.modernField]
			} else {
				encrypted, err = handler.encryptValue("secret", []byte(tc.resourceID+":"+tc.oldPath))
				require.NoError(t, err)
			}
			if tc.tamper {
				encrypted.(map[string]any)["nonce"] = "AAAAAAAAAAAAAAAA"
			}
			resourceSchema := map[string]any{"properties": map[string]any{
				tc.field: map[string]any{"x-radius-sensitive": true},
			}}
			data := map[string]any{tc.field: encrypted}
			err := handler.DecryptSensitiveFields(t.Context(), data, schema.ExtractSensitiveFieldPaths(resourceSchema, ""), testResourceID)
			require.ErrorIs(t, err, ErrFieldDecryptionFailed)
			require.Equal(t, encrypted, data[tc.field])
		})
	}
}

func TestSensitiveDataHandler_EncryptDecrypt_NestedField(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"name": "test-resource",
		"credentials": map[string]any{
			"username": "admin",
			"password": "nested-secret",
			"apiKey":   "key-12345",
		},
	}

	// Encrypt password and apiKey
	err = handler.EncryptSensitiveFields(data, []string{"credentials.password", "credentials.apiKey"}, testResourceID)
	require.NoError(t, err)

	// Verify encrypted fields
	creds := data["credentials"].(map[string]any)
	require.Equal(t, "admin", creds["username"])

	_, passwordIsEncrypted := creds["password"].(map[string]any)
	require.True(t, passwordIsEncrypted)

	_, apiKeyIsEncrypted := creds["apiKey"].(map[string]any)
	require.True(t, apiKeyIsEncrypted)

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"credentials.password", "credentials.apiKey"}, testResourceID)
	require.NoError(t, err)

	creds = data["credentials"].(map[string]any)
	require.Equal(t, "nested-secret", creds["password"])
	require.Equal(t, "key-12345", creds["apiKey"])
}

func TestSensitiveDataHandler_EncryptDecrypt_ArrayWildcard(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"name": "test-resource",
		"secrets": []any{
			map[string]any{"name": "secret1", "value": "value1"},
			map[string]any{"name": "secret2", "value": "value2"},
			map[string]any{"name": "secret3", "value": "value3"},
		},
	}

	// Encrypt all secret values
	err = handler.EncryptSensitiveFields(data, []string{"secrets[*].value"}, testResourceID)
	require.NoError(t, err)

	// Verify all values are encrypted
	secrets := data["secrets"].([]any)
	for i, s := range secrets {
		secret := s.(map[string]any)
		require.Equal(t, "secret"+string(rune('1'+i)), secret["name"])

		_, valueIsEncrypted := secret["value"].(map[string]any)
		require.True(t, valueIsEncrypted, "secret[%d].value should be encrypted", i)
	}

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"secrets[*].value"}, testResourceID)
	require.NoError(t, err)

	secrets = data["secrets"].([]any)
	for i, s := range secrets {
		secret := s.(map[string]any)
		require.Equal(t, "value"+string(rune('1'+i)), secret["value"])
	}
}

func TestSensitiveDataHandler_EncryptDecrypt_MapWildcard(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"name": "test-resource",
		"config": map[string]any{
			"database_password": "db-secret",
			"api_key":           "api-secret",
			"token":             "token-secret",
		},
	}

	// Encrypt all config values
	err = handler.EncryptSensitiveFields(data, []string{"config[*]"}, testResourceID)
	require.NoError(t, err)

	// Verify all config values are encrypted
	config := data["config"].(map[string]any)
	for key, value := range config {
		_, isEncrypted := value.(map[string]any)
		require.True(t, isEncrypted, "config[%s] should be encrypted", key)
	}

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"config[*]"}, testResourceID)
	require.NoError(t, err)

	config = data["config"].(map[string]any)
	require.Equal(t, "db-secret", config["database_password"])
	require.Equal(t, "api-secret", config["api_key"])
	require.Equal(t, "token-secret", config["token"])
}

func TestSensitiveDataHandler_EncryptDecrypt_ObjectValue(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"name": "test-resource",
		"sensitiveConfig": map[string]any{
			"password":   "secret-pass",
			"privateKey": "-----BEGIN PRIVATE KEY-----\nMIIE...",
			"nested": map[string]any{
				"deep": "value",
			},
		},
	}

	// Encrypt entire object
	err = handler.EncryptSensitiveFields(data, []string{"sensitiveConfig"}, testResourceID)
	require.NoError(t, err)

	// Verify the entire object is encrypted
	_, isEncrypted := data["sensitiveConfig"].(map[string]any)
	require.True(t, isEncrypted)

	encData := data["sensitiveConfig"].(map[string]any)
	require.NotEmpty(t, encData["encrypted"])
	require.NotEmpty(t, encData["nonce"])

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"sensitiveConfig"}, testResourceID)
	require.NoError(t, err)

	// Verify decrypted object
	config := data["sensitiveConfig"].(map[string]any)
	require.Equal(t, "secret-pass", config["password"])
	require.Equal(t, "-----BEGIN PRIVATE KEY-----\nMIIE...", config["privateKey"])

	nested := config["nested"].(map[string]any)
	require.Equal(t, "value", nested["deep"])
}

func TestSensitiveDataHandler_FieldNotFound(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"username": "admin",
	}

	// Encrypting non-existent field should be skipped (no error) - supports optional sensitive fields
	err = handler.EncryptSensitiveFields(data, []string{"password"}, testResourceID)
	require.NoError(t, err)

	// Decrypting non-existent field should be skipped (no error)
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"password"}, testResourceID)
	require.NoError(t, err)
}

func TestSensitiveDataHandler_OptionalSensitiveFields(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Simulate a resource with optional sensitive fields - only some are present
	data := map[string]any{
		"name":     "my-resource",
		"password": "secret-password", // present
		// "apiKey" is absent (optional)
		// "credentials.token" is absent (optional nested)
	}

	sensitivePaths := []string{"password", "apiKey", "credentials.token"}

	// Encrypt should succeed even though some fields are missing
	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// The present field should be encrypted
	_, isEncrypted := data["password"].(map[string]any)
	require.True(t, isEncrypted, "password should be encrypted")

	// Name should be unchanged
	require.Equal(t, "my-resource", data["name"])

	// Missing fields should not be added
	_, hasAPIKey := data["apiKey"]
	require.False(t, hasAPIKey, "apiKey should not be added")

	_, hasCredentials := data["credentials"]
	require.False(t, hasCredentials, "credentials should not be added")

	// Decrypt should also succeed
	err = handler.DecryptSensitiveFields(t.Context(), data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Verify decryption worked for the present field
	require.Equal(t, "secret-password", data["password"])
}

func TestSensitiveDataHandler_EmptyValue(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"password": "",
	}

	// Empty string should remain empty
	err = handler.EncryptSensitiveFields(data, []string{"password"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "", data["password"])
}

func TestSensitiveDataHandler_NilValue(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"password": nil,
	}

	// Nil should remain nil
	err = handler.EncryptSensitiveFields(data, []string{"password"}, testResourceID)
	require.NoError(t, err)
	require.Nil(t, data["password"])
}

func TestSensitiveDataHandler_InvalidFieldPath(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"password": "secret",
	}

	// Empty path should return error
	err = handler.EncryptSensitiveFields(data, []string{""}, testResourceID)
	require.Error(t, err)
}

func TestSensitiveDataHandler_RoundTrip_ComplexStructure(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	original := map[string]any{
		"name": "my-application",
		"database": map[string]any{
			"host":     "localhost",
			"port":     5432,
			"password": "db-password-123",
		},
		"secrets": []any{
			map[string]any{"key": "API_KEY", "value": "api-secret-value"},
			map[string]any{"key": "AUTH_TOKEN", "value": "auth-token-value"},
		},
		"config": map[string]any{
			"public_setting": "visible",
			"private_key":    "secret-key-data",
		},
	}

	sensitivePaths := []string{
		"database.password",
		"secrets[*].value",
		"config.private_key",
	}

	// Make a copy to encrypt
	data := deepCopyMap(original)

	// Encrypt
	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Verify sensitive fields are encrypted
	dbPassword := data["database"].(map[string]any)["password"]
	_, isEncrypted := dbPassword.(map[string]any)
	require.True(t, isEncrypted, "database.password should be encrypted")

	secrets := data["secrets"].([]any)
	for i, s := range secrets {
		secret := s.(map[string]any)
		_, valueEncrypted := secret["value"].(map[string]any)
		require.True(t, valueEncrypted, "secrets[%d].value should be encrypted", i)
	}

	configPrivateKey := data["config"].(map[string]any)["private_key"]
	_, isEncrypted = configPrivateKey.(map[string]any)
	require.True(t, isEncrypted, "config.private_key should be encrypted")

	// Verify non-sensitive fields are unchanged
	require.Equal(t, "my-application", data["name"])
	require.Equal(t, "localhost", data["database"].(map[string]any)["host"])
	require.Equal(t, 5432, data["database"].(map[string]any)["port"])
	require.Equal(t, "visible", data["config"].(map[string]any)["public_setting"])

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Verify values are restored
	require.Equal(t, "db-password-123", data["database"].(map[string]any)["password"])
	require.Equal(t, "api-secret-value", data["secrets"].([]any)[0].(map[string]any)["value"])
	require.Equal(t, "auth-token-value", data["secrets"].([]any)[1].(map[string]any)["value"])
	require.Equal(t, "secret-key-data", data["config"].(map[string]any)["private_key"])
}

func TestSensitiveDataHandler_FromProvider(t *testing.T) {
	ctx := t.Context()

	key, err := GenerateKey()
	require.NoError(t, err)

	provider, err := NewInMemoryKeyProvider(key)
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)
	require.NotNil(t, handler)

	// Test basic functionality
	data := map[string]any{
		"secret": "my-secret",
	}

	err = handler.EncryptSensitiveFields(data, []string{"secret"}, testResourceID)
	require.NoError(t, err)

	_, isEncrypted := data["secret"].(map[string]any)
	require.True(t, isEncrypted)

	err = handler.DecryptSensitiveFields(ctx, data, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "my-secret", data["secret"])
}

func TestSensitiveDataHandler_SpecificIndex(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"items": []any{
			map[string]any{"value": "public"},
			map[string]any{"value": "secret"},
			map[string]any{"value": "public2"},
		},
	}

	// Only encrypt second item
	err = handler.EncryptSensitiveFields(data, []string{"items[1].value"}, testResourceID)
	require.NoError(t, err)

	items := data["items"].([]any)

	// First and third should remain strings
	require.Equal(t, "public", items[0].(map[string]any)["value"])
	require.Equal(t, "public2", items[2].(map[string]any)["value"])

	// Second should be encrypted
	_, isEncrypted := items[1].(map[string]any)["value"].(map[string]any)
	require.True(t, isEncrypted)

	// Decrypt
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"items[1].value"}, testResourceID)
	require.NoError(t, err)

	require.Equal(t, "secret", items[1].(map[string]any)["value"])
}

func TestSensitiveDataHandler_DecryptWithSchema_IntegerRestoration(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Data with integer fields inside a sensitive object
	data := map[string]any{
		"name": "test-resource",
		"sensitiveConfig": map[string]any{
			"port":     5432,
			"timeout":  30,
			"password": "secret",
			"enabled":  true,
		},
	}

	// Schema that describes the sensitive field
	schema := map[string]any{
		"properties": map[string]any{
			"sensitiveConfig": map[string]any{
				"type":               "object",
				"x-radius-sensitive": true,
				"properties": map[string]any{
					"port": map[string]any{
						"type": "integer",
					},
					"timeout": map[string]any{
						"type": "integer",
					},
					"password": map[string]any{
						"type": "string",
					},
					"enabled": map[string]any{
						"type": "boolean",
					},
				},
			},
		},
	}

	sensitivePaths := []string{"sensitiveConfig"}

	// Encrypt
	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Verify it's encrypted
	_, isEncrypted := data["sensitiveConfig"].(map[string]any)["encrypted"]
	require.True(t, isEncrypted)

	// Decrypt WITH schema
	err = handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, sensitivePaths, testResourceID, schema)
	require.NoError(t, err)

	// Verify types are correctly restored
	config := data["sensitiveConfig"].(map[string]any)

	// Integers should be int64, not float64
	port, ok := config["port"].(int64)
	require.True(t, ok, "port should be int64, got %T", config["port"])
	require.Equal(t, int64(5432), port)

	timeout, ok := config["timeout"].(int64)
	require.True(t, ok, "timeout should be int64, got %T", config["timeout"])
	require.Equal(t, int64(30), timeout)

	// String should remain string
	password, ok := config["password"].(string)
	require.True(t, ok, "password should be string")
	require.Equal(t, "secret", password)

	// Boolean should remain boolean
	enabled, ok := config["enabled"].(bool)
	require.True(t, ok, "enabled should be bool")
	require.True(t, enabled)
}

func TestSensitiveDataHandler_DecryptWithSchema_NestedObjects(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Data with nested objects containing integers
	data := map[string]any{
		"credentials": map[string]any{
			"database": map[string]any{
				"host":     "localhost",
				"port":     5432,
				"maxConns": 100,
			},
			"apiKey": "secret-key",
		},
	}

	schema := map[string]any{
		"properties": map[string]any{
			"credentials": map[string]any{
				"type":               "object",
				"x-radius-sensitive": true,
				"properties": map[string]any{
					"database": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"host": map[string]any{
								"type": "string",
							},
							"port": map[string]any{
								"type": "integer",
							},
							"maxConns": map[string]any{
								"type": "integer",
							},
						},
					},
					"apiKey": map[string]any{
						"type": "string",
					},
				},
			},
		},
	}

	sensitivePaths := []string{"credentials"}

	// Encrypt and decrypt with schema
	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	err = handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, sensitivePaths, testResourceID, schema)
	require.NoError(t, err)

	// Verify nested integers are restored
	creds := data["credentials"].(map[string]any)
	db := creds["database"].(map[string]any)

	require.Equal(t, "localhost", db["host"])
	require.Equal(t, int64(5432), db["port"])
	require.Equal(t, int64(100), db["maxConns"])
	require.Equal(t, "secret-key", creds["apiKey"])
}

func TestSensitiveDataHandler_DecryptWithSchema_ArrayWithIntegers(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Sensitive object containing an array with integers
	data := map[string]any{
		"config": map[string]any{
			"ports": []any{80, 443, 8080},
			"name":  "my-config",
		},
	}

	schema := map[string]any{
		"properties": map[string]any{
			"config": map[string]any{
				"type":               "object",
				"x-radius-sensitive": true,
				"properties": map[string]any{
					"ports": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "integer",
						},
					},
					"name": map[string]any{
						"type": "string",
					},
				},
			},
		},
	}

	sensitivePaths := []string{"config"}

	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	err = handler.DecryptSensitiveFieldsWithSchema(t.Context(), data, sensitivePaths, testResourceID, schema)
	require.NoError(t, err)

	config := data["config"].(map[string]any)
	ports := config["ports"].([]any)

	require.Len(t, ports, 3)
	require.Equal(t, int64(80), ports[0])
	require.Equal(t, int64(443), ports[1])
	require.Equal(t, int64(8080), ports[2])
	require.Equal(t, "my-config", config["name"])
}

func TestSensitiveDataHandler_DecryptWithoutSchema_NoTypeCoercion(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Data with integer fields
	data := map[string]any{
		"sensitiveConfig": map[string]any{
			"port": 5432,
		},
	}

	sensitivePaths := []string{"sensitiveConfig"}

	err = handler.EncryptSensitiveFields(data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Decrypt WITHOUT schema
	err = handler.DecryptSensitiveFields(t.Context(), data, sensitivePaths, testResourceID)
	require.NoError(t, err)

	config := data["sensitiveConfig"].(map[string]any)

	// Without schema, integer should be float64 (standard JSON behavior)
	_, isFloat := config["port"].(float64)
	require.True(t, isFloat, "without schema, port should be float64, got %T", config["port"])
}

func TestGetSchemaForPath(t *testing.T) {
	schema := map[string]any{
		"properties": map[string]any{
			"credentials": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"password": map[string]any{
						"type": "string",
					},
				},
			},
			"secrets": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"value": map[string]any{
							"type": "string",
						},
					},
				},
			},
			"config": map[string]any{
				"type": "object",
				"additionalProperties": map[string]any{
					"type": "string",
				},
			},
		},
	}

	tests := []struct {
		name         string
		path         string
		expectedType string
	}{
		{
			name:         "simple-nested-field",
			path:         "credentials.password",
			expectedType: "string",
		},
		{
			name:         "array-wildcard-nested",
			path:         "secrets[*].value",
			expectedType: "string",
		},
		{
			name:         "map-wildcard",
			path:         "config[*]",
			expectedType: "string",
		},
		{
			name:         "object-field",
			path:         "credentials",
			expectedType: "object",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getSchemaForPath(schema, tt.path)
			require.NotNil(t, result)
			require.Equal(t, tt.expectedType, result["type"])
		})
	}
}

func TestSensitiveDataHandler_VersionedKeyRotation(t *testing.T) {
	ctx := t.Context()

	key1, err := GenerateKey()
	require.NoError(t, err)
	key2, err := GenerateKey()
	require.NoError(t, err)

	provider, err := NewInMemoryKeyProviderWithVersions(map[int][]byte{1: key1, 2: key2}, 1)
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	pendingV1 := map[string]any{"password": "pending-secret-v1"}
	err = handler.EncryptSensitiveFields(pendingV1, []string{"password"}, testResourceID)
	require.NoError(t, err)
	encryptedV1 := pendingV1["password"].(map[string]any)
	require.Equal(t, float64(1), encryptedV1["version"])

	err = provider.SetCurrentVersion(2)
	require.NoError(t, err)

	afterRotation := map[string]any{"password": "secret-v2"}
	err = handler.EncryptSensitiveFieldsWithContext(ctx, afterRotation, []string{"password"}, testResourceID)
	require.NoError(t, err)
	encryptedV2 := afterRotation["password"].(map[string]any)
	require.Equal(t, float64(2), encryptedV2["version"])

	rotatedWorker, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)
	retainedV1 := map[string]any{"password": pendingV1["password"]}
	err = rotatedWorker.DecryptSensitiveFields(ctx, retainedV1, []string{"password"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "pending-secret-v1", retainedV1["password"])

	delete(provider.keys, 1)

	afterPruning := map[string]any{"password": "secret-v2-after-pruning"}
	err = handler.EncryptSensitiveFieldsWithContext(ctx, afterPruning, []string{"password"}, testResourceID)
	require.NoError(t, err)
	encryptedV2AfterPruning := afterPruning["password"].(map[string]any)
	require.Equal(t, float64(2), encryptedV2AfterPruning["version"])

	worker, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	err = worker.DecryptSensitiveFields(ctx, afterRotation, []string{"password"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "secret-v2", afterRotation["password"])

	err = worker.DecryptSensitiveFields(ctx, afterPruning, []string{"password"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "secret-v2-after-pruning", afterPruning["password"])

	err = worker.DecryptSensitiveFields(ctx, pendingV1, []string{"password"}, testResourceID)
	require.ErrorIs(t, err, ErrFieldDecryptionFailed)
	require.ErrorContains(t, err, "key version not found")
}

func TestSensitiveDataHandler_KeyRefreshFailureDoesNotUseStartupKey(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	provider, err := NewInMemoryKeyProvider(key)
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromProvider(t.Context(), provider)
	require.NoError(t, err)

	delete(provider.keys, 1)

	data := map[string]any{"password": "secret"}
	err = handler.EncryptSensitiveFields(data, []string{"password"}, testResourceID)
	require.ErrorIs(t, err, ErrFieldEncryptionFailed)
	require.ErrorIs(t, err, ErrKeyNotFound)
	require.Equal(t, "secret", data["password"])
}

func TestSensitiveDataHandler_DecryptWithOldKeyVersion(t *testing.T) {
	ctx := t.Context()

	// Generate keys
	key1, err := GenerateKey()
	require.NoError(t, err)
	key2, err := GenerateKey()
	require.NoError(t, err)
	key3, err := GenerateKey()
	require.NoError(t, err)

	// Create provider with all three keys
	provider, err := NewInMemoryKeyProviderWithVersions(map[int][]byte{1: key1, 2: key2, 3: key3}, 3)
	require.NoError(t, err)

	// Create handlers for each version to encrypt data
	err = provider.SetCurrentVersion(1)
	require.NoError(t, err)
	handler1, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	err = provider.SetCurrentVersion(2)
	require.NoError(t, err)
	handler2, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	err = provider.SetCurrentVersion(3)
	require.NoError(t, err)
	handler3, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	// Encrypt data with each version
	dataV1 := map[string]any{"secret": "encrypted-with-v1"}
	dataV2 := map[string]any{"secret": "encrypted-with-v2"}
	dataV3 := map[string]any{"secret": "encrypted-with-v3"}

	err = handler1.EncryptSensitiveFields(dataV1, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	err = handler2.EncryptSensitiveFields(dataV2, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	err = handler3.EncryptSensitiveFields(dataV3, []string{"secret"}, testResourceID)
	require.NoError(t, err)

	// Using handler3 (current), should be able to decrypt all versions
	err = handler3.DecryptSensitiveFields(ctx, dataV1, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "encrypted-with-v1", dataV1["secret"])

	err = handler3.DecryptSensitiveFields(ctx, dataV2, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "encrypted-with-v2", dataV2["secret"])

	err = handler3.DecryptSensitiveFields(ctx, dataV3, []string{"secret"}, testResourceID)
	require.NoError(t, err)
	require.Equal(t, "encrypted-with-v3", dataV3["secret"])
}

func TestSensitiveDataHandler_DecryptWithMissingKeyVersion(t *testing.T) {
	ctx := t.Context()

	// Generate keys
	key1, err := GenerateKey()
	require.NoError(t, err)
	key2, err := GenerateKey()
	require.NoError(t, err)

	// Create provider with only key version 2 (simulates key 1 was removed after grace period)
	provider, err := NewInMemoryKeyProviderWithVersions(map[int][]byte{2: key2}, 2)
	require.NoError(t, err)

	// Create handler with only version 2
	handler, err := NewSensitiveDataHandlerFromProvider(ctx, provider)
	require.NoError(t, err)

	// Create data that was encrypted with version 1 (using a separate handler)
	tempProvider, _ := NewInMemoryKeyProviderWithVersions(map[int][]byte{1: key1}, 1)
	tempHandler, _ := NewSensitiveDataHandlerFromProvider(ctx, tempProvider)

	dataV1 := map[string]any{"secret": "old-secret"}
	err = tempHandler.EncryptSensitiveFields(dataV1, []string{"secret"}, testResourceID)
	require.NoError(t, err)

	// Trying to decrypt with handler that doesn't have version 1 should fail
	err = handler.DecryptSensitiveFields(ctx, dataV1, []string{"secret"}, testResourceID)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrFieldDecryptionFailed)
	require.Contains(t, err.Error(), "key version not found")
}

func TestSensitiveDataHandler_DecryptWithADMismatch(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	originalResourceID := "/planes/radius/local/resourceGroups/test/providers/Test.Resource/testResources/original"
	attackerResourceID := "/planes/radius/local/resourceGroups/test/providers/Test.Resource/testResources/attacker"

	data := map[string]any{
		"secret": "cross-resource-attack-value",
	}

	// Encrypt with the original resource ID as associated data
	err = handler.EncryptSensitiveFields(data, []string{"secret"}, originalResourceID)
	require.NoError(t, err)

	// Verify the field is encrypted
	_, isEncrypted := data["secret"].(map[string]any)
	require.True(t, isEncrypted, "secret should be encrypted")

	// Attempt to decrypt with a DIFFERENT resource ID — the AD hash will not match
	// and ChaCha20-Poly1305 authentication will reject the ciphertext.
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"secret"}, attackerResourceID)
	require.Error(t, err, "decryption must fail when resource ID does not match")
	require.ErrorIs(t, err, ErrFieldDecryptionFailed)

	// Verify the encrypted data was NOT mutated by the failed decryption attempt
	_, stillEncrypted := data["secret"].(map[string]any)
	require.True(t, stillEncrypted, "encrypted data must remain intact after failed decryption")
}

func TestSensitiveDataHandler_FullDecryptRedactWorkflow(t *testing.T) {
	// Validates the security-critical backend data flow:
	//   1. Encrypt fields (simulates frontend write to DB)
	//   2. Deep copy for recipe properties
	//   3. Decrypt the recipe copy (in-memory only)
	//   4. Derive redacted copy from the ORIGINAL encrypted data — never from decrypted
	//   5. Verify: redacted copy has nil, recipe copy has plaintext,
	//      original encrypted data is untouched
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	// Simulate DB state: resource with two sensitive fields at different nesting levels
	dbProperties := map[string]any{
		"name":   "my-resource",
		"secret": "top-secret-value",
		"nested": map[string]any{
			"password": "nested-password",
			"host":     "localhost",
		},
	}

	sensitivePaths := []string{"secret", "nested.password"}

	// Step 1: Encrypt (simulates frontend)
	err = handler.EncryptSensitiveFields(dbProperties, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Step 2: Deep copy for recipe (simulates controller deep copy before decryption)
	recipeProperties := deepCopyMap(dbProperties)

	// Step 3: Decrypt the recipe copy — in-memory only
	err = handler.DecryptSensitiveFields(t.Context(), recipeProperties, sensitivePaths, testResourceID)
	require.NoError(t, err)

	// Verify recipe properties have the decrypted plaintext values
	require.Equal(t, "top-secret-value", recipeProperties["secret"])
	require.Equal(t, "nested-password", recipeProperties["nested"].(map[string]any)["password"])
	// Non-sensitive field preserved
	require.Equal(t, "localhost", recipeProperties["nested"].(map[string]any)["host"])

	// Step 4: Derive redacted copy from the ORIGINAL dbProperties (security-critical).
	// If this were derived from recipeProperties (decrypted), a partial redaction
	// failure would persist plaintext to the database.
	redactedProperties := deepCopyMap(dbProperties)
	schema.RedactFields(redactedProperties, sensitivePaths)

	// Step 5: Verify all invariants
	// — Redacted copy: sensitive fields are nil, non-sensitive fields are preserved
	require.Nil(t, redactedProperties["secret"], "redacted secret must be nil")
	require.Nil(t, redactedProperties["nested"].(map[string]any)["password"], "redacted nested.password must be nil")
	require.Equal(t, "my-resource", redactedProperties["name"])
	require.Equal(t, "localhost", redactedProperties["nested"].(map[string]any)["host"])

	// — Original dbProperties: still contain encrypted ciphertext, not modified
	_, secretStillEncrypted := dbProperties["secret"].(map[string]any)
	require.True(t, secretStillEncrypted, "original dbProperties must still hold encrypted secret")
	_, passwordStillEncrypted := dbProperties["nested"].(map[string]any)["password"].(map[string]any)
	require.True(t, passwordStillEncrypted, "original dbProperties must still hold encrypted nested.password")

	// — Recipe properties: decrypted values are untouched by the redaction of the separate copy
	require.Equal(t, "top-secret-value", recipeProperties["secret"])
	require.Equal(t, "nested-password", recipeProperties["nested"].(map[string]any)["password"])
}

func TestSensitiveDataHandler_DecryptNonEncryptedMap(t *testing.T) {
	// When a "sensitive" field contains a plain map (not our encrypted format),
	// decryptValue should pass it through unchanged instead of returning an error.
	// This handles the case where data was written without encryption enabled.
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"config": map[string]any{
			"host": "localhost",
			"port": 5432,
		},
	}

	// Attempt to decrypt a map that was never encrypted — should pass through
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"config"}, testResourceID)
	require.NoError(t, err)

	config := data["config"].(map[string]any)
	require.Equal(t, "localhost", config["host"])
	require.Equal(t, 5432, config["port"])
}

func TestSensitiveDataHandler_EncryptDecrypt_BareIntegerField(t *testing.T) {
	// The encryptValue default case marshals non-string/non-map/non-slice types to JSON.
	// Verify that a bare integer field round-trips correctly.
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"name":       "test-resource",
		"secretPort": 5432,
	}

	// Encrypt the bare integer
	err = handler.EncryptSensitiveFields(data, []string{"secretPort"}, testResourceID)
	require.NoError(t, err)

	// Should be encrypted to a map
	_, isEncrypted := data["secretPort"].(map[string]any)
	require.True(t, isEncrypted, "secretPort should be encrypted")

	// Name should be unchanged
	require.Equal(t, "test-resource", data["name"])

	// Decrypt — without schema, JSON unmarshals integers as float64
	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"secretPort"}, testResourceID)
	require.NoError(t, err)

	// Standard JSON behavior: integers become float64 without schema
	require.Equal(t, float64(5432), data["secretPort"])
}

func TestSensitiveDataHandler_EncryptDecrypt_BareBooleanField(t *testing.T) {
	key, err := GenerateKey()
	require.NoError(t, err)

	handler, err := NewSensitiveDataHandlerFromKey(key)
	require.NoError(t, err)

	data := map[string]any{
		"secretFlag": true,
	}

	err = handler.EncryptSensitiveFields(data, []string{"secretFlag"}, testResourceID)
	require.NoError(t, err)

	_, isEncrypted := data["secretFlag"].(map[string]any)
	require.True(t, isEncrypted, "secretFlag should be encrypted")

	err = handler.DecryptSensitiveFields(t.Context(), data, []string{"secretFlag"}, testResourceID)
	require.NoError(t, err)

	require.Equal(t, true, data["secretFlag"])
}

// Helper function to deep copy a map for testing
func deepCopyMap(original map[string]any) map[string]any {
	result := make(map[string]any)
	for key, value := range original {
		switch v := value.(type) {
		case map[string]any:
			result[key] = deepCopyMap(v)
		case []any:
			result[key] = deepCopySlice(v)
		default:
			result[key] = value
		}
	}
	return result
}

func deepCopySlice(original []any) []any {
	result := make([]any, len(original))
	for i, value := range original {
		switch v := value.(type) {
		case map[string]any:
			result[i] = deepCopyMap(v)
		case []any:
			result[i] = deepCopySlice(v)
		default:
			result[i] = value
		}
	}
	return result
}
