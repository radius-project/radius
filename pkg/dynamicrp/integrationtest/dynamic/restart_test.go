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

package dynamic

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/asyncoperation/statusmanager"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/queue"
	"github.com/radius-project/radius/pkg/components/queue/inmemory"
	componentstesthost "github.com/radius-project/radius/pkg/components/testhost"
	"github.com/radius-project/radius/pkg/dynamicrp"
	"github.com/radius-project/radius/pkg/dynamicrp/server"
	"github.com/radius-project/radius/pkg/dynamicrp/testhost"
	recipecontroller "github.com/radius-project/radius/pkg/portableresources/backend/controller"
	"github.com/radius-project/radius/pkg/recipes"
	"github.com/radius-project/radius/pkg/recipes/configloader"
	"github.com/radius-project/radius/pkg/recipes/driver"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// recordingQueue keeps a copy of the last message, so that a test can deliver it again.
type recordingQueue struct {
	queue.Client
	last *queue.Message
}

func (q *recordingQueue) Enqueue(ctx context.Context, msg *queue.Message, opts ...queue.EnqueueOptions) error {
	q.last = queue.NewMessage(msg.Data)
	return q.Client.Enqueue(ctx, msg, opts...)
}

// useQueue makes the host send and receive operations with a new in-memory queue.
func useQueue(t *testing.T, options *dynamicrp.Options) (*recordingQueue, database.Client) {
	t.Helper()
	db, err := options.DatabaseProvider.GetClient(t.Context())
	require.NoError(t, err)
	recording := &recordingQueue{Client: inmemory.New(inmemory.NewInMemQueue(5 * time.Minute))}
	options.QueueProvider.SetClient(recording)
	options.StatusManager = statusmanager.New(db, recording, options.Config.Environment.RoleLocation)
	return recording, db
}

// Radius stops while the recipe of a resource with a sensitive field runs. After the restart, the operation must fail
// without running the recipe again, because the sensitive value is gone. Deploying again must work.
func Test_Dynamic_Resource_Recipe_RestartDoesNotLoseSensitiveValue(t *testing.T) {
	const password = "p@ss-from-user"

	for name, nullable := range map[string]bool{"non-nullable field": false, "nullable field": true} {
		t.Run(name, func(t *testing.T) {
			mctrl := gomock.NewController(t)
			mockDriver := driver.NewMockDriver(mctrl)
			loader := configloader.NewMockConfigurationLoader(mctrl)
			loader.EXPECT().LoadConfiguration(gomock.Any(), gomock.Any()).Return(&recipes.Configuration{}, nil).AnyTimes()
			loader.EXPECT().LoadRecipe(gomock.Any(), gomock.Any()).Return(&recipes.EnvironmentDefinition{Name: "default", Driver: "test"}, nil).AnyTimes()

			var messages *recordingQueue
			var db database.Client
			host, ucp := testhost.Start(t, testhost.TestHostOptionFunc(func(options *dynamicrp.Options) {
				messages, db = useQueue(t, options)
				options.Recipes.ConfigurationLoader = loader
				options.Recipes.Drivers = map[string]func(*dynamicrp.Options) (driver.Driver, error){
					"test": func(*dynamicrp.Options) (driver.Driver, error) { return mockDriver, nil },
				}
			}))

			createRadiusPlane(ucp)
			createResourceProvider(ucp)
			createRecipeResourceType(ucp)
			createAPIVersion(ucp, recipeResourceTypeName, map[string]any{
				"type": "object",
				"properties": map[string]any{
					"environment": map[string]any{"type": "string"},
					"password":    map[string]any{"type": "string", "nullable": nullable, "x-radius-sensitive": true},
				},
				"required": []any{"password"},
			})
			createLocation(ucp, recipeResourceTypeName)
			createResourceGroup(ucp)

			resource := map[string]any{"properties": map[string]any{"environment": testEnvironmentID, "password": password}}
			recipeStarted := make(chan struct{})
			mockDriver.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(ctx context.Context, _ driver.ExecuteOptions) (*recipes.RecipeOutput, error) {
				close(recipeStarted)
				<-ctx.Done()
				return nil, ctx.Err()
			})
			response := ucp.MakeTypedRequest(http.MethodPut, testRecipeResourceURL, resource)
			response.EqualsStatusCode(http.StatusCreated)
			<-recipeStarted
			host.Close()

			// The message is delivered again when its lock expires. Deliver it now, and backdate the operation status so
			// the worker doesn't ignore the message as a duplicate.
			operationURL, err := url.Parse(response.Raw.Header.Get("Azure-AsyncOperation"))
			require.NoError(t, err)
			status, err := db.Get(t.Context(), operationURL.Path)
			require.NoError(t, err)
			status.Data.(map[string]any)["lastUpdatedTime"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
			require.NoError(t, db.Save(t.Context(), status))
			interrupted := messages.last
			messages, _ = useQueue(t, host.Options())
			require.NoError(t, messages.Enqueue(t.Context(), interrupted))
			restarted, err := server.NewServer(host.Options())
			require.NoError(t, err)
			componentstesthost.StartHost(t, restarted, host.BaseURL())

			// The mock driver fails the test if the recipe runs again.
			operation := readOperationStatus(ucp, response)
			require.Equal(t, v1.ProvisioningStateFailed, operation.Status)
			require.Equal(t, recipecontroller.ErrSensitiveValuesRemoved.Message, operation.Error.Message)

			mockDriver.EXPECT().Execute(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, options driver.ExecuteOptions) (*recipes.RecipeOutput, error) {
				require.Equal(t, password, options.Recipe.Properties["password"])
				return recipeOutput(), nil
			})
			require.Equal(t, string(v1.ProvisioningStateSucceeded), deployRecipeResource(t, ucp, resource))
			require.Nil(t, getRecipeResourceProperties(t, ucp)["password"])
		})
	}
}
