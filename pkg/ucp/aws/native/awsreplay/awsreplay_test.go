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

package awsreplay

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/stretchr/testify/require"

	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const identityResponse = `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <GetCallerIdentityResult>
    <Arn>arn:aws:iam::123456789012:user/recorder</Arn>
    <UserId>AIDAEXAMPLE</UserId>
    <Account>123456789012</Account>
  </GetCallerIdentityResult>
</GetCallerIdentityResponse>`

func writeCassette(t *testing.T, c Cassette) string {
	file := filepath.Join(t.TempDir(), "cassette.json")
	b, err := json.Marshal(c)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(file, b, 0o644))
	return file
}

func Test_Replay(t *testing.T) {
	t.Setenv(RecordEnv, "")
	file := writeCassette(t, Cassette{
		Source: SourceAPIReference,
		Inputs: map[string]string{"SUBNET": "subnet-1"},
		Interactions: []Interaction{
			{Service: "STS", Operation: "GetCallerIdentity", Status: 200, Headers: map[string]string{"Content-Type": "text/xml"}, Body: identityResponse},
			{Service: "STS", Operation: "GetCallerIdentity", Status: 200, Headers: map[string]string{"Content-Type": "text/xml"}, Body: base64.StdEncoding.EncodeToString([]byte(identityResponse)), Binary: true},
		},
	})
	s := New(t, file)
	require.False(t, s.Recording())
	require.Equal(t, "subnet-1", s.Input("SUBNET"))
	start := time.Now()
	s.Wait(time.Hour)
	require.Less(t, time.Since(start), time.Second, "a replay doesn't wait")

	client := sts.NewFromConfig(s.Config(t.Context()))
	out, err := client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	require.Equal(t, "123456789012", aws.ToString(out.Account))
	_, err = client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)

	_, err = client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.ErrorContains(t, err, "was called after the last call")
}

// Test_LoseResponse loses the response of a call STS answered, and STS denies the SDK's retry. The call takes its
// recorded response, so the next call takes the one after it, and the error shows a retry after an attempt that may
// have reached AWS. A server error the cassette holds isn't retried.
func Test_LoseResponse(t *testing.T) {
	t.Setenv(RecordEnv, "")
	file := writeCassette(t, Cassette{
		Source: SourceAPIReference,
		Interactions: []Interaction{
			{Service: "STS", Operation: "GetCallerIdentity", Status: 200, Headers: map[string]string{"Content-Type": "text/xml"}, Body: identityResponse},
			{Service: "STS", Operation: "GetCallerIdentity", Status: 500, Headers: map[string]string{"Content-Type": "text/xml"}, Body: "<ErrorResponse><Error><Type>Receiver</Type><Code>InternalFailure</Code></Error></ErrorResponse>"},
		},
	})
	s := New(t, file)
	client := sts.NewFromConfig(s.Config(t.Context()))
	s.LoseResponse("GetCallerIdentity")
	_, err := client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.ErrorContains(t, err, "AccessDenied")
	require.True(t, awsapi.Retried(err), "the retry follows an attempt that may have reached AWS")
	require.Equal(t, 1, s.next, "the denied retry takes no recorded response")

	_, err = client.GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.ErrorContains(t, err, "InternalFailure")
	require.False(t, awsapi.Retried(err), "a recorded failure isn't retried")
}

// Test_LoseResponse_Protocols checks the errors LoseResponse answers with in each protocol, as the SDK reads them.
func Test_LoseResponse_Protocols(t *testing.T) {
	for _, tt := range []struct {
		service     string
		contentType string
		code        string
	}{
		{"EC2", "application/x-www-form-urlencoded", "UnauthorizedOperation"},
		{"IAM", "application/x-www-form-urlencoded; charset=utf-8", "AccessDenied"},
		{"LakeFormation", "application/json", "AccessDeniedException"},
		{"Chime SDK Voice", "", "AccessDeniedException"},
	} {
		req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
		require.NoError(t, err)
		req = req.WithContext(awsmiddleware.SetServiceID(req.Context(), tt.service))
		if tt.contentType != "" {
			req.Header.Set("Content-Type", tt.contentType)
		}
		resp, err := failed(req, http.StatusForbidden)
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
		require.Contains(t, string(body), tt.code, tt.service)
	}
	req, err := http.NewRequest(http.MethodPost, "https://example.com", nil)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/cbor")
	_, err = failed(req, http.StatusForbidden)
	require.ErrorContains(t, err, "doesn't support the protocol")
}

func Test_Replay_WrongOperation(t *testing.T) {
	t.Setenv(RecordEnv, "")
	file := writeCassette(t, Cassette{Interactions: []Interaction{{Service: "STS", Operation: "AssumeRole", Status: 200}}})
	s := New(t, file)
	_, err := sts.NewFromConfig(s.Config(t.Context())).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.ErrorContains(t, err, "call 1 in "+file+" is STS AssumeRole, but the handler called STS GetCallerIdentity")
	s.next = 1
}

// Test_Record records a call to a fake AWS, and checks that the cassette keeps no account ID, no scrubbed value, and
// only the response headers the SDK needs.
func Test_Record(t *testing.T) {
	const account = "999988887777"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		w.Header().Set("X-Amzn-Requestid", "kept-out")
		_, _ = w.Write([]byte(strings.ReplaceAll(identityResponse, "123456789012", account) + "<!-- p@ssw0rd -->"))
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "recorded", "cassette.json")
	s := &Session{t: t, file: file, recording: true, identity: &sts.GetCallerIdentityOutput{Account: aws.String(account)}, cassette: Cassette{Source: SourceRecorded, Inputs: map[string]string{}}}
	t.Setenv("ROLE", "arn:aws:iam::"+account+":role/r")
	require.Equal(t, "arn:aws:iam::"+account+":role/r", s.Input("ROLE"), "a recording sends the real value")
	s.Scrub("p@ssw0rd", "")

	cfg := aws.Config{
		Region:       Region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
		HTTPClient:   &http.Client{Transport: recorder{s: s, next: http.DefaultTransport}},
	}
	out, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	require.Equal(t, account, aws.ToString(out.Account), "the test sees AWS's real response")
	require.NoError(t, s.save())

	b, err := os.ReadFile(file)
	require.NoError(t, err)
	saved := string(b)
	require.NotContains(t, saved, account)
	require.NotContains(t, saved, "p@ssw0rd")
	require.NotContains(t, saved, "kept-out")
	require.NotContains(t, saved, "AKIA")
	require.Contains(t, saved, "xxxxxxxx")

	var c Cassette
	require.NoError(t, json.Unmarshal(b, &c))
	require.Equal(t, "arn:aws:iam::123456789012:role/r", c.Inputs["ROLE"])
	require.Len(t, c.Interactions, 1)
	i := c.Interactions[0]
	require.Equal(t, "STS", i.Service)
	require.Equal(t, "GetCallerIdentity", i.Operation)
	require.Equal(t, map[string]string{"Content-Type": "text/xml"}, i.Headers)
	require.Contains(t, i.Request, "Action=GetCallerIdentity")
	require.False(t, i.Binary)
}

// Test_Record_ScrubAccount records a response and an input that name a second account, and checks that the cassette
// holds OtherAccount in its place, while the recording account still becomes Account.
func Test_Record_ScrubAccount(t *testing.T) {
	const account, other = "999988887777", "444455556666"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		body := strings.ReplaceAll(identityResponse, "arn:aws:iam::123456789012:user/recorder", "arn:aws:iam::"+other+":root")
		_, _ = w.Write([]byte(strings.ReplaceAll(body, "123456789012", account)))
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "cassette.json")
	s := &Session{t: t, file: file, recording: true, identity: &sts.GetCallerIdentityOutput{Account: aws.String(account)}, cassette: Cassette{Source: SourceRecorded, Inputs: map[string]string{}}}
	t.Setenv("RADIUS_REC_OTHER_ACCOUNT", other)
	s.ScrubAccount(s.Input("RADIUS_REC_OTHER_ACCOUNT"))
	s.ScrubAccount(other)

	cfg := aws.Config{
		Region:       Region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
		HTTPClient:   &http.Client{Transport: recorder{s: s, next: http.DefaultTransport}},
	}
	_, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
	require.NoError(t, err)
	require.NoError(t, s.save())

	b, err := os.ReadFile(file)
	require.NoError(t, err)
	require.NotContains(t, string(b), other)
	var c Cassette
	require.NoError(t, json.Unmarshal(b, &c))
	require.Equal(t, OtherAccount, c.Inputs["RADIUS_REC_OTHER_ACCOUNT"])
	require.Contains(t, c.Interactions[0].Body, "<Arn>arn:aws:iam::"+OtherAccount+":root</Arn>")
	require.Contains(t, c.Interactions[0].Body, "<Account>123456789012</Account>", "the identity response names the recording account")
}

// Test_Record_Identity records the caller identity from a fake AWS, and checks that the cassette keeps the fixed
// account ID, user ID, and principal name in place of the identity that recorded it.
func Test_Record_Identity(t *testing.T) {
	const account = "999988887777"
	tests := []struct {
		name   string
		arn    string
		userID string
		names  []string
		want   string
	}{
		{
			name:   "user",
			arn:    "arn:aws:iam::" + account + ":user/team/alice",
			userID: "AIDA5EXAMPLEUSERID123",
			names:  []string{"alice"},
			want:   "arn:aws:iam::123456789012:user/team/radius-recording",
		},
		{
			name:   "assumed role",
			arn:    "arn:aws:sts::" + account + ":assumed-role/RecorderRole/alice@example.com",
			userID: "AROA5EXAMPLEROLEID123:alice@example.com",
			names:  []string{"RecorderRole", "alice@example.com"},
			want:   "arn:aws:sts::123456789012:assumed-role/radius-recording/radius-recording",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := strings.NewReplacer("arn:aws:iam::123456789012:user/recorder", tt.arn, "AIDAEXAMPLE", tt.userID, "123456789012", account).Replace(identityResponse)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/xml")
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()

			identity := &sts.GetCallerIdentityOutput{Account: aws.String(account), Arn: aws.String(tt.arn), UserId: aws.String(tt.userID)}
			file := filepath.Join(t.TempDir(), "cassette.json")
			s := &Session{t: t, file: file, recording: true, identity: identity, cassette: Cassette{Source: SourceRecorded, Inputs: map[string]string{}}}
			cfg := aws.Config{
				Region:       Region,
				Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
				BaseEndpoint: aws.String(server.URL),
				HTTPClient:   &http.Client{Transport: recorder{s: s, next: http.DefaultTransport}},
			}
			out, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), &sts.GetCallerIdentityInput{})
			require.NoError(t, err)
			require.Equal(t, tt.arn, aws.ToString(out.Arn), "the test sees AWS's real response")
			require.NoError(t, s.save())

			b, err := os.ReadFile(file)
			require.NoError(t, err)
			saved := string(b)
			require.NotContains(t, saved, tt.userID)
			for _, name := range tt.names {
				require.NotContains(t, saved, name)
			}

			var c Cassette
			require.NoError(t, json.Unmarshal(b, &c))
			require.Len(t, c.Interactions, 1)
			require.Contains(t, c.Interactions[0].Body, "<Arn>"+tt.want+"</Arn>")
			require.Contains(t, c.Interactions[0].Body, "<UserId>AIDAREPLAY</UserId>")
			require.Contains(t, c.Interactions[0].Body, "<Account>123456789012</Account>")
		})
	}
}

// Test_Record_EscapedIdentity records a form request that carries the caller's names, which the SDK percent-encodes,
// and checks that the cassette keeps neither the names nor the user ID in any form.
func Test_Record_EscapedIdentity(t *testing.T) {
	const account = "999988887777"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><AssumeRoleResult></AssumeRoleResult></AssumeRoleResponse>`))
	}))
	defer server.Close()

	identity := &sts.GetCallerIdentityOutput{
		Account: aws.String(account),
		Arn:     aws.String("arn:aws:sts::" + account + ":assumed-role/Recorder+Role/alice@example.com"),
		UserId:  aws.String("AROA5EXAMPLEROLEID123:alice@example.com"),
	}
	file := filepath.Join(t.TempDir(), "cassette.json")
	s := &Session{t: t, file: file, recording: true, identity: identity, cassette: Cassette{Source: SourceRecorded, Inputs: map[string]string{}}}
	cfg := aws.Config{
		Region:       Region,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIA", "secret", ""),
		BaseEndpoint: aws.String(server.URL),
		HTTPClient:   &http.Client{Transport: recorder{s: s, next: http.DefaultTransport}},
	}
	_, err := sts.NewFromConfig(cfg).AssumeRole(t.Context(), &sts.AssumeRoleInput{
		RoleArn:         aws.String("arn:aws:iam::" + account + ":role/Recorder+Role"),
		RoleSessionName: aws.String("alice@example.com"),
		PolicyArns:      []types.PolicyDescriptorType{{Arn: aws.String("AROA5EXAMPLEROLEID123:alice@example.com")}},
	})
	require.NoError(t, err)
	require.NoError(t, s.save())

	b, err := os.ReadFile(file)
	require.NoError(t, err)
	saved := string(b)
	for _, v := range []string{"alice", "Recorder", "AROA5EXAMPLEROLEID123"} {
		require.NotContains(t, saved, v)
	}
	require.Contains(t, saved, "RoleSessionName=radius-recording")
	require.Contains(t, saved, "role%2Fradius-recording")
}

func Test_Text(t *testing.T) {
	require.Equal(t, "", text([]byte{0xff, 0xfe}))
	require.Equal(t, `{"a":1}`, text([]byte(`{"a":1}`)))
	require.Equal(t, "Action=Describe&Name=x", text([]byte("Name=x&Action=Describe")))
}

// Test_New_Recording checks that a recording session saves its cassette when the test ends, and that Wait sleeps.
func Test_New_Recording(t *testing.T) {
	t.Setenv(RecordEnv, "1")
	t.Setenv("RADIUS_REC_SUBNET", "subnet-1")
	file := filepath.Join(t.TempDir(), "saved", "cassette.json")
	t.Run("record", func(t *testing.T) {
		s := New(t, file)
		require.True(t, s.Recording())
		require.Equal(t, "subnet-1", s.Input("RADIUS_REC_SUBNET"))
		start := time.Now()
		s.Wait(time.Millisecond)
		require.GreaterOrEqual(t, time.Since(start), time.Millisecond)
	})

	b, err := os.ReadFile(file)
	require.NoError(t, err)
	var c Cassette
	require.NoError(t, json.Unmarshal(b, &c))
	require.Equal(t, SourceRecorded, c.Source)
	require.Equal(t, map[string]string{"RADIUS_REC_SUBNET": "subnet-1"}, c.Inputs)
}

// Test_Scrub checks that a scrubbed value is removed in every form a body can carry it in.
func Test_Scrub(t *testing.T) {
	s := &Session{identity: &sts.GetCallerIdentityOutput{Account: aws.String("999988887777")}}
	secret := `p@ss "w0rd"+&$!/`
	s.Scrub(secret)
	escaped, err := json.Marshal(secret)
	require.NoError(t, err)
	for _, body := range []string{
		secret,
		"Action=Modify&MasterUserPassword=" + url.QueryEscape(secret),
		`{"MasterUserPassword":` + string(escaped) + `}`,
		`{"definition":"` + base64.StdEncoding.EncodeToString([]byte(secret)) + `"}`,
		"arn:aws:iam::999988887777:role/r",
	} {
		scrubbed := s.scrub([]byte(body))
		require.Len(t, scrubbed, len(body), "the length stays the same")
		require.NotContains(t, text(scrubbed), "w0rd")
		require.NotContains(t, string(scrubbed), "999988887777")
	}
}

// Test_ScrubKeepsJSONValid checks that scrubbing a value that starts or ends with a quote, which JSON escapes, leaves
// the body valid JSON with the escape intact.
func Test_ScrubKeepsJSONValid(t *testing.T) {
	for _, secret := range []string{`pa"`, `"pa`, `"pa"`, `pa\`} {
		s := &Session{}
		s.Scrub(secret)
		body, err := json.Marshal(map[string]string{"Password": secret})
		require.NoError(t, err)
		scrubbed := s.scrub(body)
		var parsed map[string]string
		require.NoError(t, json.Unmarshal(scrubbed, &parsed), "%q scrubs to %s", secret, scrubbed)
		require.NotEqual(t, secret, parsed["Password"])
		require.NotContains(t, parsed["Password"], "pa")
	}
}

// Test_CleanupContext checks that a cleanup gets a context that is still live, though Go canceled t.Context() before
// cleanups ran, and that it ends.
func Test_CleanupContext(t *testing.T) {
	t.Run("in a cleanup", func(t *testing.T) {
		t.Cleanup(func() {
			require.Error(t, t.Context().Err())
			ctx, cancel := CleanupContext(t)
			defer cancel()
			require.NoError(t, ctx.Err())
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.WithinDuration(t, time.Now().Add(cleanupTimeout), deadline, time.Minute)
		})
	})
}
