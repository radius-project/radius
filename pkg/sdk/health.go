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

package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
)

// ErrRadiusNotInstalled is the error reported when Radius is not installed for a connection.
type ErrRadiusNotInstalled struct {
}

// Is checks if the given error is an instance of ErrRadiusNotInstalled.
func (*ErrRadiusNotInstalled) Is(other error) bool {
	_, ok := other.(*ErrRadiusNotInstalled)
	return ok
}

// ErrRadiusNotInstalled returns an error message when a Radius installation cannot be found.
func (*ErrRadiusNotInstalled) Error() string {
	return "a Radius installation could not be found. Use 'rad install kubernetes' to install"
}

// TestConnection tests the provided connection to determine if the Radius API is responding. This
// will return ErrRadiusNotInstalled when it can be determined that Radius is not installed, and
// a generic error for other failure conditions.
//
// Creating a new connection with the various New functions in this package does not call TestConnection
// automatically. This allows a connection to be created before Radius has been installed.
func TestConnection(ctx context.Context, connection Connection) error {
	req, err := createHealthCheckRequest(connection.Endpoint())
	if err != nil {
		return err
	}

	resp, err := connection.Client().Do(req)
	if err != nil {
		return err
	}

	if resp.StatusCode == http.StatusNotFound {
		return &ErrRadiusNotInstalled{}
	} else if resp.StatusCode >= 400 {
		return reportErrorFromResponse(resp)
	}

	return nil
}

func createHealthCheckRequest(url string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "application/json")
	return req, nil
}

// healthCheckError reports a failed health check. Its message describes the
// response, and it unwraps to the response's *azcore.ResponseError so callers
// can match its status and ARM error code.
type healthCheckError struct {
	message string
	cause   error
}

func (e *healthCheckError) Error() string { return e.message }

func (e *healthCheckError) Unwrap() error { return e.cause }

// newHealthCheckError returns a healthCheckError for resp, whose body is body.
func newHealthCheckError(message string, resp *http.Response, body []byte) error {
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return &healthCheckError{message: message, cause: runtime.NewResponseError(resp)}
}

// armErrorMessage describes an ARM error response body, or returns "" when body
// carries no ARM error code.
func armErrorMessage(statusCode int, body []byte) string {
	var armErr struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &armErr) != nil || armErr.Error.Code == "" {
		return ""
	}
	message := fmt.Sprintf("The Radius API status check failed with status code %d and error code %s", statusCode, armErr.Error.Code)
	if armErr.Error.Message != "" {
		message += ": " + armErr.Error.Message
	}
	return message
}

func reportErrorFromResponse(resp *http.Response) error {
	message := &strings.Builder{}
	_, _ = message.WriteString("An unknown error was returned while testing Radius API status:\n")
	_, _ = message.WriteString(fmt.Sprintf("Status Code: %d\n", resp.StatusCode))

	_, _ = message.WriteString("Response Headers:\n")
	keys := []string{}
	for key := range resp.Header {
		keys = append(keys, key)
	}

	sort.Strings(keys)
	for _, key := range keys {
		for _, value := range resp.Header[key] {
			_, _ = message.WriteString(fmt.Sprintf("  %s: %s\n", key, value))
		}
	}

	if resp.Body == nil {
		_, _ = message.WriteString("Response Body: (empty)\n")
	} else {
		defer resp.Body.Close()

		_, _ = message.WriteString("Response Body:\n")
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			_, _ = message.WriteString(fmt.Sprintf("  Error reading response body: %s\n", err))
			return newHealthCheckError(message.String(), resp, nil)
		}

		if armMessage := armErrorMessage(resp.StatusCode, b); armMessage != "" {
			return newHealthCheckError(armMessage, resp, b)
		}

		_, _ = message.Write(b)
		_, _ = message.WriteString("\n")
		return newHealthCheckError(message.String(), resp, b)
	}

	return newHealthCheckError(message.String(), resp, nil)
}
