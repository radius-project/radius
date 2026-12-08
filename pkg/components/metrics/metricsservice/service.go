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

package metricsservice

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/components/metrics"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"go.opentelemetry.io/contrib/instrumentation/runtime"
)

// Service implements the metrics service.
type Service struct {
	Options          *Options
	StartupProof     *mtls.StartupProof
	AggregationProof *mtls.AggregationProof
}

// Name returns the name of the metrics service.
func (s *Service) Name() string {
	return "Metrics Collector"
}

// Run creates a new server for exposing an endpoint to collect metrics from. It sets up a
// Prometheus exporter, initializes metrics, creates an HTTP server and handles shutdown based
// on the context, returning an error if one occurs.
func (s *Service) Run(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	pme, err := NewPrometheusExporter(s.Options)
	if err != nil {
		return err
	}

	err = runtime.Start(runtime.WithMinimumReadMemStatsInterval(time.Second))
	if err != nil {
		logger.Error(err, "failed to start runtime metrics")
	}

	err = metrics.InitMetrics()
	if err != nil {
		logger.Error(err, "failed to initialize metrics")
	}

	mux, err := s.handler(pme.Handler)
	if err != nil {
		return err
	}
	metricsPort := strconv.Itoa(s.Options.Prometheus.Port)
	server := &http.Server{
		Addr:              ":" + metricsPort,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(ln net.Listener) context.Context {
			return ctx
		},
	}

	// Handle shutdown based on the context
	go func() {
		<-ctx.Done()
		// We don't care about shutdown errors
		_ = server.Shutdown(ctx)
	}()

	logger.Info(fmt.Sprintf("Metrics Server listening on localhost port: '%s'...", metricsPort))
	err = server.ListenAndServe()
	if err == http.ErrServerClosed {
		// We expect this, safe to ignore.
		logger.Info("Server stopped...")
		return nil
	} else if err != nil {
		return err
	}

	logger.Info("Server stopped...")
	return nil
}

func (s *Service) handler(metrics http.Handler) (http.Handler, error) {
	if s.StartupProof != nil && s.Options.Prometheus.Path == mtls.StartupProofPath {
		return nil, fmt.Errorf("metrics path conflicts with the TLS startup proof endpoint")
	}
	if s.AggregationProof != nil && s.Options.Prometheus.Path == mtls.AggregationProofPath {
		return nil, fmt.Errorf("metrics path conflicts with the aggregation serving proof endpoint")
	}
	mux := http.NewServeMux()
	mux.Handle(s.Options.Prometheus.Path, metrics)
	if s.StartupProof != nil {
		mux.Handle(mtls.StartupProofPath, s.StartupProof)
	}
	if s.AggregationProof != nil {
		mux.Handle(mtls.AggregationProofPath, s.AggregationProof)
	}
	return mux, nil
}
