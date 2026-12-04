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

package trackedresource

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-logr/logr"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

const (
	retryCount     = 10
	retryDelay     = time.Second * 3
	requestTimeout = time.Second * 10
)

// NewUpdater creates a new Updater.
func NewUpdater(databaseClient database.Client, httpClient *http.Client) *Updater {
	return &Updater{
		DatabaseClient: databaseClient,
		Client:         httpClient,
		AttemptCount:   retryCount,
		RetryDelay:     retryDelay,
		RequestTimeout: requestTimeout,
	}
}

// Updater is a utility struct that can perform updates on tracked resources.
type Updater struct {
	// DatabaseClient is the database client used to access the database.
	DatabaseClient database.Client

	// Client is the HTTP client used to make requests to the downstream API.
	Client *http.Client

	// AttemptCount is the number of times to attempt a request and database update.
	AttemptCount int

	// RetryDelay is the delay between retries.
	RetryDelay time.Duration

	// RequestTimeout is the timeout used for requests to the downstream API.
	RequestTimeout time.Duration
}

// InProgressErr signifies that the resource is currently in a non-terminal state.
type InProgressErr struct {
}

// Error returns the error message.
func (e *InProgressErr) Error() string {
	return "resource is still being provisioned"
}

// Is returns true if the other error is an InProgressErr.
func (e *InProgressErr) Is(other error) bool {
	_, ok := other.(*InProgressErr)
	return ok
}

// trackedResourceState holds the state of a tracked resource as reported by the downstream API.
// This only defines the fields we use, so many fields returned by the API are omitted.
type trackedResourceState struct {
	ID         string                         `json:"id"`
	Name       string                         `json:"name"`
	Type       string                         `json:"type"`
	Properties trackedResourceStateProperties `json:"properties"`
}

type trackedResourceStateProperties struct {
	ProvisioningState *v1.ProvisioningState `json:"provisioningState,omitempty"`
}

// Update updates a tracked resource.
//
// This function return attempt to update the state using optimistic concurrency and will retry on the following
// conditions:
//
// - Downstream failure or timeout
// - Database failure
// - Optimistic concurrency failure
// - Resource is still being provisioned (provisioning state is non-terminal)
func (u *Updater) Update(ctx context.Context, downstream string, id resources.ID, apiVersion string) error {
	logger := ucplog.FromContextOrDiscard(ctx)
	destination, err := url.Parse(downstream)
	if err != nil {
		return err
	}

	destination = destination.JoinPath(id.String())

	query := destination.Query()
	query.Set("api-version", apiVersion)
	destination.RawQuery = query.Encode()

	// Tracking ID is the ID of the TrackedResourceEntry that will store the data.
	//
	// Example:
	//	id: /planes/radius/local/resourceGroups/test-group/providers/Applications.Core/applications/test-app
	//	trackingID: /planes/radius/local/resourceGroups/test-group/providers/System.Resources/trackingResourceEntries/test-app-ec291e26078b7ea8a74abfac82530005a0ecbf15
	trackingID := IDFor(id)

	logger = logger.WithValues("id", id, "trackingID", trackingID, "destination", destination.String())
	logger.V(ucplog.LevelDebug).Info("updating tracked resource")
	for attempt := 1; attempt <= u.AttemptCount; attempt++ {
		logger := logger.WithValues("attempt", attempt)
		ctx := logr.NewContext(ctx, logger)
		logger.V(ucplog.LevelDebug).Info("beginning attempt")

		err := u.run(ctx, id, destination, apiVersion)
		if errors.Is(err, &InProgressErr{}) && attempt == u.AttemptCount {
			// Preserve the InprogressErr for the last attempt.
			return err
		} else if err != nil {
			logger.Error(err, "attempt failed", "delay", u.RetryDelay)
			time.Sleep(u.RetryDelay)
			continue
		}

		logger.V(ucplog.LevelDebug).Info("tracked resource processing completed successfully")
		return nil
	}

	return fmt.Errorf("failed to update tracked resource after %d attempts", u.AttemptCount)
}

// ResolveTrackingEntry reads the tracking entry for id from the database, preferring the
// current (SHA-256) tracking ID and falling back to the legacy (SHA-1) tracking ID written
// by older versions of Radius.
//
// It returns the tracking ID to operate under (the current ID when the resource is not yet
// tracked) and the existing stored object, if any. Existing entries continue to be maintained
// under whichever ID they were created with until they are deleted; new entries are created
// under the current ID. This keeps the SHA-1 -> SHA-256 migration non-breaking. See
// https://github.com/radius-project/radius/issues/8084.
func ResolveTrackingEntry(ctx context.Context, client database.Client, id resources.ID) (resources.ID, *database.Object, error) {
	currentID := IDFor(id)
	obj, err := client.Get(ctx, currentID.String())
	if err == nil {
		return currentID, obj, nil
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return currentID, nil, err
	}

	// No entry under the current ID; fall back to the legacy ID in case this resource was
	// tracked by an older version of Radius.
	legacyID := LegacyIDFor(id)
	obj, err = client.Get(ctx, legacyID.String())
	if err == nil {
		return legacyID, obj, nil
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return currentID, nil, err
	}

	// The migration may have moved the entry to the current ID between the two reads. It saves the current entry
	// before it deletes the legacy entry, so one more read of the current ID finds it.
	obj, err = client.Get(ctx, currentID.String())
	if err == nil {
		return currentID, obj, nil
	} else if !errors.Is(err, &database.ErrNotFound{}) {
		return currentID, nil, err
	}

	return currentID, nil, nil
}

// SaveCondition returns the option that saves a tracking entry that was read as obj: an update conditioned on the
// ETag of obj, or, when no entry was found, a create that fails if another writer created the entry since. Neither
// overwrites a concurrent write, such as an operation queued for the resource or the migration of its entry.
func SaveCondition(obj *database.Object) database.SaveOptions {
	if obj == nil {
		return database.WithCreateOnly()
	}

	return database.WithETag(obj.ETag)
}

// otherTrackingEntry reads the entry for id stored under the tracking ID other than trackingID, if any. An interrupted
// migration leaves an entry under both IDs, and if the resource is gone, the one left behind would keep listing it.
func otherTrackingEntry(ctx context.Context, client database.Client, id resources.ID, trackingID resources.ID) (resources.ID, *database.Object, error) {
	other := LegacyIDFor(id)
	if strings.EqualFold(trackingID.String(), other.String()) {
		other = IDFor(id)
	}

	obj, err := client.Get(ctx, other.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return other, nil, nil
	} else if err != nil {
		return other, nil, err
	}

	return other, obj, nil
}

// deleteTrackingEntry deletes the tracking entry trackingID as it was read, obj. Nothing is deleted if no entry was
// read, and a concurrent update makes the delete fail and be retried, so an entry created or updated after it was read,
// for example for a resource that was created again, is kept.
func deleteTrackingEntry(ctx context.Context, client database.Client, trackingID resources.ID, obj *database.Object) error {
	if obj == nil {
		return nil
	}

	err := client.Delete(ctx, trackingID.String(), database.WithETag(obj.ETag))
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}

	return err
}

// deleteMigratedCopy deletes the copy of a gone resource's legacy entry that the migration saved under the current
// tracking ID after the entries were read, if any. trackingID and existing are the entry that was read and deleted,
// and other the entry read under the other tracking ID. A migrator deletes such a copy itself when it finds the legacy
// entry gone, but not if another migrator changed the copy meanwhile. The migration copies only idle entries, and a
// request for a resource created again queues an operation on its entry, so an idle entry is such a copy, unless the
// operation of a resource created again already finished. gone therefore checks that the resource is still gone, and
// the entry is deleted only as it was read before that check.
func deleteMigratedCopy(ctx context.Context, client database.Client, id resources.ID, trackingID resources.ID, existing *database.Object, other *database.Object, gone func(context.Context) (bool, error)) error {
	currentID := IDFor(id)
	if existing == nil || other != nil || strings.EqualFold(trackingID.String(), currentID.String()) {
		return nil
	}

	obj, err := client.Get(ctx, currentID.String())
	if errors.Is(err, &database.ErrNotFound{}) {
		return nil
	} else if err != nil {
		return err
	}

	entry := datamodel.GenericResource{}
	if err := obj.As(&entry); err != nil {
		return err
	}

	if state := entry.AsyncProvisioningState; state != "" && !state.IsTerminal() {
		return nil
	}

	if stillGone, err := gone(ctx); err != nil || !stillGone {
		// A resource created again keeps its entry. After an error, the operation is retried and finds the entry.
		return err
	}

	err = deleteTrackingEntry(ctx, client, currentID, obj)
	if errors.Is(err, &database.ErrConcurrency{}) {
		// The entry changed after it was read, for example because a request queued an operation on it.
		return nil
	}

	return err
}

func (u *Updater) run(ctx context.Context, id resources.ID, destination *url.URL, apiVersion string) error {
	logger := ucplog.FromContextOrDiscard(ctx)

	// Read the existing tracking entry, preferring the current (SHA-256) tracking ID and falling
	// back to the legacy (SHA-1) tracking ID written by older versions of Radius. We operate under
	// whichever ID the entry already exists so the migration is non-breaking.
	trackingID, obj, err := ResolveTrackingEntry(ctx, u.DatabaseClient, id)
	if err != nil {
		return err
	}

	existing := obj
	entry := datamodel.GenericResourceFromID(id, trackingID)
	entry.Properties.APIVersion = apiVersion
	if obj != nil {
		err := obj.As(&entry)
		if err != nil {
			return err
		}
	}

	// Read the entry under the other tracking ID before the resource is fetched too, so that only entries that existed
	// before the fetch are deleted if the resource is gone.
	otherID, other, err := otherTrackingEntry(ctx, u.DatabaseClient, id, trackingID)
	if err != nil {
		return err
	}

	data, err := u.fetch(ctx, destination)
	if err != nil {
		return err
	}

	if data == nil {
		// Resource was not found. We can delete the tracked resource entry, under both of its tracking IDs, as they were
		// before the fetch.
		logger.V(ucplog.LevelDebug).Info("deleting tracked resource entry")
		if err := deleteTrackingEntry(ctx, u.DatabaseClient, trackingID, existing); err != nil {
			return err
		}

		if err := deleteTrackingEntry(ctx, u.DatabaseClient, otherID, other); err != nil {
			return err
		}

		return deleteMigratedCopy(ctx, u.DatabaseClient, id, trackingID, existing, other, func(ctx context.Context) (bool, error) {
			data, err := u.fetch(ctx, destination)
			return data == nil && err == nil, err
		})
	} else if data.Properties.ProvisioningState != nil && !data.Properties.ProvisioningState.IsTerminal() {
		// Resource is still being provisioned. We should not update anything yet.
		logger.V(ucplog.LevelDebug).Info("resource is still being provisioned")
		return &InProgressErr{}
	}

	// If we get here we're ready to save the changes for a create/update.
	//
	// Mark the resource as provisioned. This will will "reset" the lock on the resource.
	entry.AsyncProvisioningState = v1.ProvisioningStateSucceeded
	if data.Properties.ProvisioningState != nil {
		entry.AsyncProvisioningState = *data.Properties.ProvisioningState
	}

	obj = &database.Object{
		ID:   trackingID.String(),
		Data: entry,
	}
	logger.V(ucplog.LevelDebug).Info("updating tracked resource entry")
	err = u.DatabaseClient.Save(ctx, obj, SaveCondition(existing))
	if errors.Is(err, &database.ErrConcurrency{}) {
		logger.V(ucplog.LevelDebug).Info("tracked resource was updated concurrently")
		return &InProgressErr{}
	} else if err != nil {
		return err
	}

	return completeOtherEntry(ctx, u.DatabaseClient, otherID, other, entry.AsyncProvisioningState)
}

// completeOtherEntry saves the terminal state to the entry under the other tracking ID, as it was read before the
// resource was fetched, if that entry is busy. A request that resolved that entry before the migration copied it marks
// it busy, and an update for the resource resolves, and completes, the current entry, so the busy entry could keep the
// migration, which removes only idle entries, waiting. The fetch saw the resource after that request changed it. An
// entry that changed since it was read is left to the request that changed it.
func completeOtherEntry(ctx context.Context, client database.Client, otherID resources.ID, other *database.Object, state v1.ProvisioningState) error {
	if other == nil {
		return nil
	}

	entry := datamodel.GenericResource{}
	if err := other.As(&entry); err != nil {
		return err
	}

	if entry.AsyncProvisioningState == "" || entry.AsyncProvisioningState.IsTerminal() {
		return nil
	}

	entry.AsyncProvisioningState = state
	err := client.Save(ctx, &database.Object{ID: otherID.String(), Data: &entry}, database.WithETag(other.ETag))
	if errors.Is(err, &database.ErrConcurrency{}) || errors.Is(err, &database.ErrNotFound{}) {
		return nil
	}

	return err
}

func (u *Updater) fetch(ctx context.Context, destination *url.URL) (*trackedResourceState, error) {
	logger := ucplog.FromContextOrDiscard(ctx)

	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	logger.V(ucplog.LevelDebug).Info("fetching resource")
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, destination.String(), nil)
	if err != nil {
		return nil, err
	}
	// Retain the component-aware transport, but never let a downstream response
	// turn a resource read into a request to another endpoint.
	client := *u.Client
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return fmt.Errorf("tracked resource redirects are not allowed")
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	logger.V(ucplog.LevelDebug).Info("resource fetched", "status", response.StatusCode)

	defer response.Body.Close()
	if !u.isJSONResponse(response) {
		return nil, fmt.Errorf("response is not JSON. Content-Type: %q", response.Header.Get("Content-Type"))
	}

	if response.StatusCode == 404 {
		return nil, nil
	}

	if response.StatusCode >= 400 {
		return nil, u.reportRequestFailure(response)
	}

	data := &trackedResourceState{}
	decoder := json.NewDecoder(response.Body)
	err = decoder.Decode(data)
	if err != nil {
		return nil, err
	}

	return data, nil
}

func (u *Updater) isJSONResponse(response *http.Response) bool {
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil {
		return false
	}

	if contentType == "application/json" {
		return true
	} else if contentType == "text/json" {
		return true
	} else if strings.HasSuffix(contentType, "+json") {
		return true
	}

	return false
}

func (u *Updater) reportRequestFailure(response *http.Response) error {
	data := v1.ErrorResponse{}

	decoder := json.NewDecoder(response.Body)
	err := decoder.Decode(&data)
	if err != nil {
		return err
	}

	body, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}

	return fmt.Errorf("request failed with status code %s:\n%s", response.Status, body)
}
