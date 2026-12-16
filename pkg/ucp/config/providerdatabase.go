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

package config

import (
	"context"
	"errors"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/databaseprovider"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/ucp/dataaccess"
)

// ErrProviderEnqueue is returned by the producer queue a provider holds in enforce mode.
var ErrProviderEnqueue = errors.New("providers enqueue work only through UCP data access")

// NewProviderDatabase returns the store a resource provider uses. In off and dryRun modes it
// opens the configured database. In enforce it never opens it: the provider's only store is
// the UCP component store, so the provider needs no database credentials or RBAC.
func NewProviderDatabase(ctx context.Context, option *UCPOptions, authorization authz.Options, configured databaseprovider.Options) (database.Client, *dataaccess.Client, error) {
	client, err := NewDataAccessClientFromUCPConfig(option, authorization)
	if err != nil {
		return nil, nil, err
	}
	if client != nil {
		return dataaccess.NewComponentStore(client), client, nil
	}
	store, err := databaseprovider.FromOptions(configured).GetClient(ctx)
	if err != nil {
		return nil, nil, err
	}
	return store, nil, nil
}

// NewProviderProducerQueue returns the status-manager queue a provider uses in enforce mode.
// Every call fails: work is enqueued by UCP's holder-checked enqueue, and workers consume their
// own queue through a separate client.
func NewProviderProducerQueue() queue.Client {
	return producerQueue{}
}

type producerQueue struct{}

func (producerQueue) Enqueue(context.Context, *queue.Message, ...queue.EnqueueOptions) error {
	return ErrProviderEnqueue
}

func (producerQueue) Dequeue(context.Context, queue.QueueClientConfig) (*queue.Message, error) {
	return nil, ErrProviderEnqueue
}

func (producerQueue) FinishMessage(context.Context, *queue.Message) error { return ErrProviderEnqueue }

func (producerQueue) ExtendMessage(context.Context, *queue.Message) error { return ErrProviderEnqueue }
