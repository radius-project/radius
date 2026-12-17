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

package ucp

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/radius-project/radius/pkg/authz"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/stretchr/testify/require"
)

type planeWorkKey struct{}

func boundWork(ctx context.Context) (execution.AWSPlaneWork, bool) {
	work, ok := ctx.Value(planeWorkKey{}).(execution.AWSPlaneWork)
	return work, ok
}

var testPlaneWork = execution.AWSPlaneWork{
	RecordID:   "record-a",
	ResourceID: "/planes/aws/aws/accounts/123456789012/regions/us-west-2/providers/aws.s3/bucket/b",
	Action:     "aws.s3/bucket/write",
}

type recordingPlaneIssuer struct {
	work []credentialbroker.AWSPlaneWork
}

func (i *recordingPlaneIssuer) AWSPlaneToken(_ context.Context, work credentialbroker.AWSPlaneWork) (*credentialbroker.AWSToken, error) {
	i.work = append(i.work, work)
	return &credentialbroker.AWSToken{AccessKeyID: "ASIA-" + work.RecordID, SecretAccessKey: "s", SessionToken: "t"}, nil
}

type registeredCredential struct{ calls int }

func (r *registeredCredential) Retrieve(context.Context) (aws.Credentials, error) {
	r.calls++
	return aws.Credentials{AccessKeyID: "AKIAREGISTERED", SecretAccessKey: "s"}, nil
}

// The broker's credential retrieval also covers DeferredAWSPlaneIssuer (not ready, then set) and
// executionAWSPlaneBinding (bound work is copied; unbound work reports no record).
func TestConfigureAWSPlane(t *testing.T) {
	config := func(mode authz.Mode) *Config {
		return &Config{Authorization: authz.Options{Mode: mode}}
	}

	for _, mode := range []authz.Mode{authz.ModeOff, authz.ModeDryRun} {
		t.Run(string(mode)+" keeps the registered credential", func(t *testing.T) {
			registered := &registeredCredential{}
			cfg := aws.Config{Credentials: registered}
			require.NoError(t, ConfigureAWSPlane(&cfg, config(mode), nil))
			require.Same(t, registered, cfg.Credentials)
		})
	}

	t.Run("enforce brokers bound work and fails unbound work closed", func(t *testing.T) {
		registered := &registeredCredential{}
		issuer := &recordingPlaneIssuer{}
		deferred := &DeferredAWSPlaneIssuer{}
		cfg := aws.Config{Credentials: registered}
		require.NoError(t, configureAWSPlane(&cfg, config(authz.ModeEnforce), deferred, executionAWSPlaneBinding{bound: boundWork}))

		bound := context.WithValue(t.Context(), planeWorkKey{}, testPlaneWork)
		_, err := cfg.Credentials.Retrieve(bound)
		require.ErrorIs(t, err, ErrAWSPlaneIssuerNotReady)

		deferred.Set(issuer)
		credentials, err := cfg.Credentials.Retrieve(bound)
		require.NoError(t, err)
		require.Equal(t, "ASIA-record-a", credentials.AccessKeyID)
		require.Equal(t, []credentialbroker.AWSPlaneWork{{
			RecordID: testPlaneWork.RecordID, ResourceID: testPlaneWork.ResourceID, Action: testPlaneWork.Action,
		}}, issuer.work)

		_, err = cfg.Credentials.Retrieve(t.Context())
		require.ErrorIs(t, err, ucp_aws.ErrNoBoundRecord)
		require.Zero(t, registered.calls)
	})

	// P9 consumes AWS-route bindings but production issues none, so the real execution binding is
	// absent on every AWS-plane context. In Enforce that absence is refused before the broker is
	// asked, with or without an issuer, and never falls back to the registered credential.
	for name, ready := range map[string]bool{"without an issuer": false, "with a ready issuer": true} {
		t.Run("enforce refuses the absent production binding "+name, func(t *testing.T) {
			registered := &registeredCredential{}
			issuer := &recordingPlaneIssuer{}
			var deferred *DeferredAWSPlaneIssuer
			if ready {
				deferred = &DeferredAWSPlaneIssuer{}
				deferred.Set(issuer)
			}
			cfg := aws.Config{Credentials: registered}
			require.NoError(t, ConfigureAWSPlane(&cfg, config(authz.ModeEnforce), deferred))
			_, err := cfg.Credentials.Retrieve(context.WithValue(t.Context(), planeWorkKey{}, testPlaneWork))
			require.ErrorIs(t, err, ucp_aws.ErrNoBoundRecord)
			require.Empty(t, issuer.work, "an absent binding must never reach the broker as a grant")
			require.Zero(t, registered.calls)
		})
	}
}
