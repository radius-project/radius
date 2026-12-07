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

package execution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/hosting"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"k8s.io/utils/clock"
)

const cleanupInterval = time.Hour

// CleanupService runs retention passes within the UCP host's lifetime.
type CleanupService struct {
	provider *databaseprovider.DatabaseProvider
	clock    clock.WithTicker
}

var _ hosting.Service = (*CleanupService)(nil)

// NewCleanupService uses UCP's configured database without exposing approval mutations.
func NewCleanupService(provider *databaseprovider.DatabaseProvider) *CleanupService {
	return &CleanupService{provider: provider, clock: clock.RealClock{}}
}

// Name returns the service name.
func (s *CleanupService) Name() string {
	return "ucp execution cleanup"
}

// Run performs a startup pass and hourly passes until the host cancels ctx.
// Errors are logged and retried on the next tick, including conditional conflicts.
func (s *CleanupService) Run(ctx context.Context) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	ticker := s.clock.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return nil
		}
		if err := s.cleanup(ctx); err != nil {
			if !errors.Is(err, ctx.Err()) {
				logger.Error(err, "Execution cleanup failed; will retry on the next tick", "retryAfter", cleanupInterval.String())
			}
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C():
		}
	}
}

func (s *CleanupService) cleanup(ctx context.Context) error {
	db, err := s.provider.GetClient(ctx)
	if err != nil {
		return fmt.Errorf("get execution cleanup database client: %w", err)
	}
	return NewStore(db, s.clock.Now).Cleanup(ctx)
}
