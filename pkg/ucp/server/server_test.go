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

package server

import (
	"context"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/metrics/metricsservice"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/radius-project/radius/pkg/authz"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/components/profiler/profilerservice"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
)

func Test_NewServer(t *testing.T) {
	t.Run("keeps the AWS clients that are set", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		cc := ucp_aws.NewMockAWSCloudControlClient(ctrl)
		options := &ucp.Options{Config: &ucp.Config{}, AWSClients: ucp_aws.Clients{CloudControl: cc, CloudFormation: ucp_aws.NewMockAWSCloudFormationClient(ctrl), Kafka: ucp_aws.NewMockAWSKafkaClient(ctrl)},
			Controller: &execution.ControllerHost{}}
		host, err := NewServer(t.Context(), options)
		require.NoError(t, err)
		require.Contains(t, host.Services, options.Controller, "the controller authority is hosted")
		require.Same(t, cc, options.AWSClients.CloudControl)
	})

	t.Run("fails when the AWS configuration cannot be loaded", func(t *testing.T) {
		t.Setenv("AWS_PROFILE", "radius-test-profile-that-does-not-exist")
		_, err := NewServer(t.Context(), &ucp.Options{Config: &ucp.Config{}})
		require.Error(t, err)
	})
}

func Test_NewServer_Profiler(t *testing.T) {
	profilers := func(t *testing.T, config profilerservice.Options) []*profilerservice.Service {
		t.Helper()
		ctrl := gomock.NewController(t)
		host, err := NewServer(t.Context(), &ucp.Options{
			Config: &ucp.Config{Profiler: config},
			AWSClients: ucp_aws.Clients{
				CloudControl:   ucp_aws.NewMockAWSCloudControlClient(ctrl),
				CloudFormation: ucp_aws.NewMockAWSCloudFormationClient(ctrl),
				Kafka:          ucp_aws.NewMockAWSKafkaClient(ctrl),
			},
		})
		require.NoError(t, err)
		var services []*profilerservice.Service
		for _, service := range host.Services {
			if profiler, ok := service.(*profilerservice.Service); ok {
				services = append(services, profiler)
			}
		}
		return services
	}

	t.Run("not registered by default", func(t *testing.T) {
		require.Empty(t, profilers(t, profilerservice.Options{Port: 6060}))
	})

	t.Run("registered service binds the configured port", func(t *testing.T) {
		// Keep the port occupied so startup has a deterministic bind error.
		listener, err := net.Listen("tcp", ":0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		port := listener.Addr().(*net.TCPAddr).Port
		services := profilers(t, profilerservice.Options{Enabled: true, Port: port})
		require.Len(t, services, 1)

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err = services[0].Run(ctx)
		var bindErr *net.OpError
		require.ErrorAs(t, err, &bindErr)
		require.Equal(t, "listen", bindErr.Op)
		require.Equal(t, port, bindErr.Addr.(*net.TCPAddr).Port)
	})
}

func TestNewServerExecutionCleanup(t *testing.T) {
	for _, mode := range []authz.Mode{"", authz.ModeOff, authz.ModeDryRun, authz.ModeEnforce} {
		for _, policyEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/policy=%t", mode, policyEnabled), func(t *testing.T) {
				ctrl := gomock.NewController(t)
				options := &ucp.Options{
					Config:           &ucp.Config{Authorization: authz.Options{Mode: mode}},
					DatabaseProvider: databaseprovider.FromMemory(),
					AWSClients: ucp_aws.Clients{
						CloudControl:   ucp_aws.NewMockAWSCloudControlClient(ctrl),
						CloudFormation: ucp_aws.NewMockAWSCloudFormationClient(ctrl),
						Kafka:          ucp_aws.NewMockAWSKafkaClient(ctrl),
					},
				}
				if policyEnabled {
					catalog, err := authorization.NewCatalog(nil)
					require.NoError(t, err)
					store, err := authorization.NewPolicyStore(inmemory.NewClient(), catalog, nil, nil)
					require.NoError(t, err)
					options.UserAuthorization, err = authorization.NewPolicyRuntime(store, nil)
					require.NoError(t, err)
					options.Config.UserAuthorization.Enabled = true
				}
				host, err := NewServer(t.Context(), options)
				require.NoError(t, err)
				// The initializer and the default-enabled SHA-256 migration services.
				expectedServices := 4
				if policyEnabled {
					expectedServices++
					require.Contains(t, host.Services, options.UserAuthorization)
				}
				count := 0
				for _, service := range host.Services {
					if _, ok := service.(*execution.CleanupService); ok {
						count++
						synctest.Test(t, func(t *testing.T) {
							db, err := options.DatabaseProvider.GetClient(t.Context())
							require.NoError(t, err)
							store := execution.NewStore(db, func() time.Time { return time.Now().Add(-9 * 24 * time.Hour) })
							record, _, err := store.CreateRecord(t.Context(), model.Approval{
								Subject: "user", Submitter: "deployment-engine",
								Application: "/app", Environment: "/env",
								Actions: []string{"write"}, Targets: []string{"/resource"},
								TemplateDigest: "sha256:approved",
							}, time.Time{})
							require.NoError(t, err)
							ctx, cancel := context.WithCancel(t.Context())
							defer cancel()
							done := make(chan error, 1)
							go func() { done <- service.Run(ctx) }()
							synctest.Wait()
							_, _, err = store.GetRecord(ctx, record.ID)
							require.ErrorIs(t, err, &database.ErrNotFound{}, "hosted cleanup must use the configured provider")
							cancel()
							require.NoError(t, <-done)
						})
					}
				}
				if mode == "" || mode == authz.ModeOff {
					require.Zero(t, count, "Off runs no cleanup")
					require.Len(t, host.Services, expectedServices)
				} else {
					require.Equal(t, 1, count)
					require.Len(t, host.Services, expectedServices+1)
				}
			})
		}
	}
}

func TestNewServerRejectsLegacyAggregationProof(t *testing.T) {
	t.Setenv("UCP_AGGREGATION_STARTUP_PROOF_ENABLED", "true")
	for _, scenario := range []string{"configured metrics", "disabled metrics", "missing prometheus", "dynamic port", "invalid port", "path collision"} {
		t.Run(scenario, func(t *testing.T) {
			options := &ucp.Options{Config: &ucp.Config{}}
			options.Config.Metrics = metricsservice.Options{Enabled: true,
				Prometheus: &metricsservice.PrometheusOptions{Port: 9090, Path: "/metrics"}}
			switch scenario {
			case "disabled metrics":
				options.Config.Metrics.Enabled = false
			case "missing prometheus":
				options.Config.Metrics.Prometheus = nil
			case "dynamic port":
				options.Config.Metrics.Prometheus.Port = 0
			case "invalid port":
				options.Config.Metrics.Prometheus.Port = 65536
			case "path collision":
				options.Config.Metrics.Prometheus.Path = mtls.AggregationProofPath
			}
			_, err := NewServer(t.Context(), options)
			require.ErrorContains(t, err, "legacy aggregation proof endpoint is unavailable")
		})
	}
}

func TestNewServerPolicyRuntime(t *testing.T) {
	t.Setenv("AWS_PROFILE", "radius-test-profile-that-does-not-exist")
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	store, err := authorization.NewPolicyStore(inmemory.NewClient(), catalog, nil, nil)
	require.NoError(t, err)
	runtime, err := authorization.NewPolicyRuntime(store, nil)
	require.NoError(t, err)

	for _, tt := range []struct {
		name    string
		enabled bool
		runtime *authorization.PolicyRuntime
	}{
		{name: "unconfigured"},
		{name: "configured", enabled: true, runtime: runtime},
	} {
		t.Run(tt.name, func(t *testing.T) {
			options := &ucp.Options{
				Config:            &ucp.Config{UserAuthorization: authorization.RuntimeOptions{Enabled: tt.enabled}},
				UserAuthorization: tt.runtime,
				AWSClients: ucp_aws.Clients{
					CloudControl:   ucp_aws.NewMockAWSCloudControlClient(gomock.NewController(t)),
					CloudFormation: ucp_aws.NewMockAWSCloudFormationClient(gomock.NewController(t)),
					Kafka:          ucp_aws.NewMockAWSKafkaClient(gomock.NewController(t)),
				},
			}
			host, err := NewServer(t.Context(), options)
			require.NoError(t, err)
			count := 0
			for _, service := range host.Services {
				if service.Name() == runtime.Name() {
					require.Same(t, tt.runtime, service)
					count++
				}
			}
			if tt.enabled {
				require.Equal(t, 1, count)
			} else {
				require.Zero(t, count)
			}
		})
	}
}
