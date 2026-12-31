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

// Package apiserverstore stores resources using the Kubernetes API Server - using CRDs as a key-value store.
// We don't represent UCP data directly as Kubernetes resources because that would require the creation of
// many types. The complex hierarchies of data that are possible for UCP aren't a good fit for Kubernetes
// data model.
//
// Our strategy is to use the resource name and hash of the object name in order to derive a *likely*-unique
// kubernetes object name. Then we affix labels to the object that match its scopes so we can easily author queries.
//
// Since this scheme allows collisions we need to use optimistic concurrency controls when writing and
// consider the possibility of multiple resources being present when reading.
//
// Each Kubernetes Resource object stores a list of UCP resources. Since we use truncated SHA-256 hashes,
// we expect collisions to be extremely rare. The only case we need to be concerned about is when collisions
// cause the total size of the Kubernetes Resource object to be larger than the 8mb limit of Kubernetes.
//
// This scheme allows us to perform O(1) reads and writes for key-based lookups while still handling
// collisions.
//
// The kubernetes resource names we use are built according to the following format:
//
//	<resource name>.<id hash>
//
// We also use a labeling scheme to attach each root scope segment and the resource type as a label to the
// Kubernetes objects. This allows us to filter the number of objects we transact with using the labels as hints.
package apiserverstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/radius-project/radius/pkg/components/database"
	ucpv1alpha1 "github.com/radius-project/radius/pkg/components/database/apiserverstore/api/ucp.dev/v1alpha1"
	"github.com/radius-project/radius/pkg/components/database/databaseutil"
	"github.com/radius-project/radius/pkg/hashutil"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/ucp/util/etag"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/util/wait"
	runtimeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// LabelKind is used to determine whether an object holds scopes or resources. Conflicts are not possible due to the way we do naming.
	// Each Kubernetes object holds only scopes or only resources.
	LabelKind = "ucp.dev/kind"

	// LabelScopeFormat is used format a label that describes the scope. The placeholder is replaced by the scope type (eg: resourceGroup).
	LabelScopeFormat = "ucp.dev/scope-%s"

	// LabelResourceType is used as the key of a label describing the resource type.
	LabelResourceType = "ucp.dev/resource-type"

	// LabelValueMultiple is used as the label value when a resource matches multiple scopes or types due to
	// hash collision.
	LabelValueMultiple = "m_u_l_t_i_p_l_e"

	// RetryCount is the number of retries we will make on optimistic concurrency failures. The need for retries is **rare** because
	// it only happens on concurrent operations to the same UCP resource or on a hash collision.
	RetryCount = 10
)

// NewAPIServerClient creates a new APIServerClient object which is used to interact with the API server.
func NewAPIServerClient(client runtimeclient.Client, namespace string) *APIServerClient {
	return &APIServerClient{client: client, namespace: namespace}
}

var _ database.Client = (*APIServerClient)(nil)

type APIServerClient struct {
	client    runtimeclient.Client
	namespace string

	// readyChan is used for testing concurrency behavior. This will be signaled when the client is ready to perform a write.
	readyChan chan<- struct{}

	// waitChan is used for testing concurrency behavior. This will be read from before the client performs a write.
	waitChan <-chan struct{}
}

// Query searches for objects in the store that match the given query and returns them.
//
// A query returns every match in one page unless it is a sweep page (see database.WithSweepPaging) with a page size.
// A sweep page reads at most that many Kubernetes objects, so it can return more items when objects hold several
// entries, or fewer, down to none, because the label selector only narrows the objects to read.
func (c *APIServerClient) Query(ctx context.Context, query database.Query, options ...database.QueryOptions) (*database.ObjectQueryResult, error) {
	if ctx == nil {
		return nil, &database.ErrInvalid{Message: "invalid argument. 'ctx' is required"}
	}
	err := query.Validate()
	if err != nil {
		return nil, &database.ErrInvalid{Message: fmt.Sprintf("invalid argument. Query is invalid: %s", err.Error())}
	}

	selector, err := createLabelSelector(query)
	if err != nil {
		return nil, err
	}

	config := database.NewQueryConfig(options...)
	if config.SweepPaging && config.MaxQueryItemCount > 0 {
		return c.querySweepPage(ctx, query, selector, config)
	}

	rs := ucpv1alpha1.ResourceList{}
	err = c.list(ctx, &rs, runtimeclient.InNamespace(c.namespace), runtimeclient.MatchingLabelsSelector{Selector: selector})
	if err != nil {
		return nil, err
	}

	listed := map[string]*ucpv1alpha1.Resource{}
	for i := range rs.Items {
		listed[rs.Items[i].Name] = &rs.Items[i]
	}
	items, err := selectEntries(ctx, query, rs.Items, func(id resources.ID) (bool, error) {
		return entryIndex(listed[resourceName(id)], id) != nil, nil
	})
	if err != nil {
		return nil, err
	}

	return &database.ObjectQueryResult{Items: items}, nil
}

// querySweepPage reads one page of a sweep with a Kubernetes list limit and continue token. The pages of a sweep read
// one snapshot of the store, and a legacy copy is checked against its current object in that snapshot, so the pages
// select the same copies as one unpaged query.
//
// The API server expires a continue token when it compacts the snapshot, after a few minutes. The token it then returns
// continues the sweep in the latest snapshot, so an entry that changes in between can be missed or visited twice. A
// sweep tolerates that, while starting over could keep a long sweep from finishing.
func (c *APIServerClient) querySweepPage(ctx context.Context, query database.Query, selector labels.Selector, config database.DatabaseOptions) (*database.ObjectQueryResult, error) {
	read := func(token string) (*ucpv1alpha1.ResourceList, error) {
		page := &ucpv1alpha1.ResourceList{}
		err := c.list(ctx, page, runtimeclient.InNamespace(c.namespace), runtimeclient.MatchingLabelsSelector{Selector: selector},
			runtimeclient.Limit(int64(config.MaxQueryItemCount)), runtimeclient.Continue(token))
		return page, err
	}

	page, err := read(config.PaginationToken)
	var expired *apierrors.StatusError
	if apierrors.IsResourceExpired(err) && errors.As(err, &expired) && expired.ErrStatus.Continue != "" {
		ucplog.FromContextOrDiscard(ctx).Info("Continuing an expired sweep in the latest snapshot", "resourceType", query.ResourceType)
		page, err = read(expired.ErrStatus.Continue)
	}
	if err != nil {
		return nil, err
	}

	listed := map[string]*ucpv1alpha1.Resource{}
	for i := range page.Items {
		listed[page.Items[i].Name] = &page.Items[i]
	}
	items, err := selectEntries(ctx, query, page.Items, func(id resources.ID) (bool, error) {
		name := resourceName(id)
		if current, ok := listed[name]; ok {
			return entryIndex(current, id) != nil, nil
		}
		if page.ResourceVersion == "" {
			return false, fmt.Errorf("the list of %s returned no resource version", query.ResourceType)
		}

		// The current object is on another page. Read it from the snapshot of this page.
		found := ucpv1alpha1.ResourceList{}
		err := c.list(ctx, &found, runtimeclient.InNamespace(c.namespace), runtimeclient.MatchingLabelsSelector{Selector: selector},
			runtimeclient.MatchingFields{"metadata.name": name},
			&runtimeclient.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: page.ResourceVersion, ResourceVersionMatch: metav1.ResourceVersionMatchExact}})
		if err != nil {
			return false, err
		}
		for i := range found.Items {
			if entryIndex(&found.Items[i], id) != nil {
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}

	return &database.ObjectQueryResult{Items: items, PaginationToken: page.Continue}, nil
}

// selectEntries returns the entries of objects that match query.
//
// A resource can be stored under both its current (SHA-256) object name and its legacy (SHA-1) object name, for
// example while it is being moved or after an older writer created a second copy. Reads return the current copy, so
// a query selects that copy first and then applies filters: a stale legacy copy must not match a filter that the copy
// reads return does not match. An entry outside its current object is selected only when hasCurrent reports that the
// current object holds no copy of it.
func selectEntries(ctx context.Context, query database.Query, objects []ucpv1alpha1.Resource, hasCurrent func(id resources.ID) (bool, error)) ([]database.Object, error) {
	var results []database.Object
	selected := map[string]bool{}
	for i := range objects {
		resource := &objects[i]
		for j := range resource.Entries {
			entry := &resource.Entries[j]
			id, err := resources.Parse(entry.ID)
			if err != nil {
				// Ignore invalid IDs when querying, we don't want a single piece of bad data to
				// break all queries.
				logger := ucplog.FromContextOrDiscard(ctx)
				logger.Error(err, "found an invalid resource id as part of a query", "name", resource.Name, "namespace", resource.Namespace)
				continue
			}

			if !databaseutil.IDMatchesQuery(id, query) {
				continue
			}

			if resource.Name != resourceName(id) {
				current, err := hasCurrent(id)
				if err != nil {
					return nil, err
				} else if current {
					continue
				}
			}

			key := strings.ToLower(entry.ID)
			if selected[key] {
				continue
			}
			selected[key] = true

			converted, err := readEntry(entry)
			if err != nil {
				return nil, err
			}

			match, err := converted.MatchesFilters(query.Filters)
			if err != nil {
				return nil, err
			} else if !match {
				continue
			}

			results = append(results, *converted)
		}
	}

	return results, nil
}

// Get retrieves an object from the store given its ID, or returns an error if the object does not exist or if an error occurs.
func (c *APIServerClient) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	if ctx == nil {
		return nil, &database.ErrInvalid{Message: "invalid argument. 'ctx' is required"}
	}
	parsed, err := resources.Parse(id)
	if err != nil {
		return nil, &database.ErrInvalid{Message: "invalid argument. 'id' must be a valid resource id"}
	}
	if parsed.IsEmpty() {
		return nil, &database.ErrInvalid{Message: "invalid argument. 'id' must not be empty"}
	}
	if parsed.IsResourceCollection() || parsed.IsScopeCollection() {
		return nil, &database.ErrInvalid{Message: "invalid argument. 'id' must refer to a named resource, not a collection"}
	}

	resource := ucpv1alpha1.Resource{}
	err = c.getResourceWithFallback(ctx, parsed, &resource)
	if err != nil && apierrors.IsNotFound(err) {
		return nil, &database.ErrNotFound{ID: id}
	} else if err != nil {
		return nil, err
	}

	obj, err := read(&resource, parsed)
	if err != nil {
		return nil, err
	} else if obj == nil {
		return nil, &database.ErrNotFound{ID: id}
	}

	return obj, nil
}

// Delete deletes a resource from the store, returning an error if the resource does not exist or if there is a concurrency conflict.
func (c *APIServerClient) Delete(ctx context.Context, id string, options ...database.DeleteOptions) error {
	if ctx == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'ctx' is required"}
	}
	parsed, err := resources.Parse(id)
	if err != nil {
		return &database.ErrInvalid{Message: "invalid argument. 'id' must be a valid resource id"}
	}
	if parsed.IsEmpty() {
		return &database.ErrInvalid{Message: "invalid argument. 'id' must not be empty"}
	}
	if parsed.IsResourceCollection() || parsed.IsScopeCollection() {
		return &database.ErrInvalid{Message: "invalid argument. 'id' must refer to a named resource, not a collection"}
	}

	config := database.NewDeleteConfig(options...)

	// removed holds the ETags of the copies this delete removed. A later attempt that finds no copy succeeds, and one
	// that finds a copy of a removed value removes it without checking the ETag again.
	removed := map[string]bool{}
	err = c.doWithRetry(func() (bool, error) {
		current, legacy, err := c.storedObjects(ctx, parsed)
		if err != nil {
			return false, err
		}

		currentIndex, legacyIndex := entryIndex(current, parsed), entryIndex(legacy, parsed)
		if currentIndex == nil && legacyIndex == nil {
			switch {
			case len(removed) > 0:
				// The remaining copy was removed concurrently.
				return false, nil
			case !holdsEntries(current) && !holdsEntries(legacy) && config.ETag != "":
				return false, &database.ErrConcurrency{}
			default:
				return false, &database.ErrNotFound{ID: id}
			}
		}

		// Reads return the current copy, so it decides whether the ETag matches.
		first := ""
		if currentIndex != nil {
			first = current.Entries[*currentIndex].ETag
		} else {
			first = legacy.Entries[*legacyIndex].ETag
		}
		if config.ETag != "" && config.ETag != first && !removed[first] {
			return false, &database.ErrConcurrency{}
		}

		record, recorded := migrationRecord{}, false
		if current != nil {
			record, recorded, err = migrationRecordOf(current, parsed)
			if err != nil {
				return false, err
			}
		}

		c.synchronize()

		// An entry that had a legacy copy keeps a tombstone in its current object, see annotationMigration. It is written
		// before any copy is removed, so a migrator that read the legacy copy cannot write a copy of it afterwards.
		tombstone := legacyIndex != nil || recorded
		if legacyIndex != nil && record.State != recordDeleted {
			current, err = c.writeTombstone(ctx, current, parsed)
			if isRetryable(err) || apierrors.IsNotFound(err) {
				return true, err // RETRY this!
			} else if err != nil {
				return false, err
			}
		}

		// Every copy is removed, so a read cannot fall back to a copy the delete left behind. The copy reads return is
		// removed last, so a concurrent read finds the resource until the delete completes.
		if legacyIndex != nil {
			etag := legacy.Entries[*legacyIndex].ETag
			err = c.removeEntry(ctx, legacy, *legacyIndex)
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return true, err // RETRY this!
			} else if err != nil {
				return false, err
			}
			removed[etag] = true
		}

		if currentIndex != nil {
			etag := current.Entries[*currentIndex].ETag
			if tombstone {
				err = c.retireEntry(ctx, current, *currentIndex, parsed)
			} else {
				err = c.removeEntry(ctx, current, *currentIndex)
			}
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return true, err // RETRY this!
			} else if err != nil {
				return false, err
			}
			removed[etag] = true
		}

		return false, nil
	})

	return err
}

// storedObjects reads the Kubernetes objects that can store an entry for id: the current (SHA-256) object, then the
// legacy (SHA-1) object. Either is nil if it does not exist. An entry has two copies while it is moved to its current
// object name, after an interrupted move, or when an older writer created a second copy. If neither object holds the
// entry, the current object is read again: the migration may have moved the entry between the two reads, and it writes
// the current copy before it removes the legacy copy.
func (c *APIServerClient) storedObjects(ctx context.Context, id resources.ID) (*ucpv1alpha1.Resource, *ucpv1alpha1.Resource, error) {
	read := func(name string) (*ucpv1alpha1.Resource, error) {
		resource := &ucpv1alpha1.Resource{}
		err := c.get(ctx, runtimeclient.ObjectKey{Namespace: c.namespace, Name: name}, resource)
		if apierrors.IsNotFound(err) {
			return nil, nil
		} else if err != nil {
			return nil, err
		}
		return resource, nil
	}

	current, err := read(resourceName(id))
	if err != nil {
		return nil, nil, err
	}

	legacy, err := read(legacyResourceName(id))
	if err != nil {
		return nil, nil, err
	}

	if entryIndex(current, id) != nil || entryIndex(legacy, id) != nil {
		return current, legacy, nil
	}

	current, err = read(resourceName(id))
	if err != nil {
		return nil, nil, err
	}

	return current, legacy, nil
}

// entryIndex returns the index of the entry for id in resource, or nil if resource is nil or holds no such entry.
func entryIndex(resource *ucpv1alpha1.Resource, id resources.ID) *int {
	if resource == nil {
		return nil
	}

	return findIndex(resource, id)
}

// holdsEntries reports whether resource exists and stores any entry. An object that holds only the migration records a
// delete left does not count.
func holdsEntries(resource *ucpv1alpha1.Resource) bool {
	return resource != nil && len(resource.Entries) > 0
}

// Save saves an object to the store, or updates an existing object if it already exists, and returns an error if the operation fails.
func (c *APIServerClient) Save(ctx context.Context, obj *database.Object, options ...database.SaveOptions) error {
	if ctx == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'ctx' is required"}
	}
	if obj == nil {
		return &database.ErrInvalid{Message: "invalid argument. 'obj' is required"}
	}

	id, err := resources.Parse(obj.ID)
	if err != nil {
		return err
	}

	config := database.NewSaveConfig(options...)
	if config.CreateOnly && config.ETag != "" {
		return &database.ErrInvalid{Message: "invalid argument. 'CreateOnly' cannot be combined with an ETag"}
	}

	// written is the entry a save wrote to the legacy object of the entry.
	var written *ucpv1alpha1.ResourceEntry
	err = c.doWithRetry(func() (bool, error) {
		written = nil
		name, resource, found, err := c.getResourceForSave(ctx, id)
		if err != nil {
			return false, err
		}

		// These need to be initialized if we're creating the object.
		resource.Name = name
		resource.Namespace = c.namespace

		converted, err := convert(obj)
		if err != nil {
			return false, err
		}

		// Set the ETag so the caller can see the computed value.
		obj.ETag = converted.ETag

		index := findIndex(&resource, id)
		if index != nil && config.CreateOnly {
			return false, &database.ErrConcurrency{}
		} else if index == nil && config.ETag != "" {
			// The ETag is only meaning for a replace/update operation not a create. We treat
			// the absence of the resource as a match failure.
			return false, &database.ErrConcurrency{}
		} else if index == nil {
			resource.Entries = append(resource.Entries, *converted)
		} else {
			if config.ETag != "" && config.ETag != resource.Entries[*index].ETag {
				return false, &database.ErrConcurrency{}
			}

			if name == legacyResourceName(id) {
				written = converted.DeepCopy()
			}
			resource.Entries[*index] = *converted
		}

		// A save to the current object makes its value no longer the copy the migration made, even if it writes the same
		// value, so neither the migration nor a save to the legacy object replaces it with a legacy value (see isCopy).
		if name == resourceName(id) {
			record, recorded, err := migrationRecordOf(&resource, id)
			if err != nil {
				return false, err
			} else if recorded && record.State == recordMigrated && record.ETag != "" {
				record.ETag = ""
				if err := setMigrationRecord(&resource, id, record); err != nil {
					return false, err
				}
			}
		}

		resource.Labels = assignLabels(&resource)

		c.synchronize()

		if found {
			// The migration deletes a legacy object when it moved its last entry, so NotFound is retried as well.
			err = c.client.Update(ctx, &resource)
			if err != nil && (apierrors.IsConflict(err) || apierrors.IsNotFound(err)) {
				return true, err // Retry this!
			} else if err != nil {
				return false, err
			}
		} else {
			err = c.client.Create(ctx, &resource)
			if err != nil && apierrors.IsConflict(err) {
				return true, err // Retry this!
			} else if err != nil && apierrors.IsAlreadyExists(err) {
				return true, err // Retry this!
			} else if err != nil {
				return false, err
			}
		}

		return false, nil
	})
	if isTooLarge(err) {
		return &database.ErrTooLarge{Err: err}
	} else if err != nil || written == nil {
		return err
	}

	return c.reconcileLegacyWrite(ctx, id, *written, config.ETag != "")
}

// isTooLarge reports whether the API server rejected a write because of the object's size. Only the API server's own
// limit has a typed error. A smaller object can exceed the limit of etcd or of the API server's etcd client, which the
// API server reports as an internal error that only the message identifies.
func isTooLarge(err error) bool {
	if err == nil {
		return false
	}
	return apierrors.IsRequestEntityTooLargeError(err) ||
		strings.Contains(err.Error(), "etcdserver: request is too large") ||
		strings.Contains(err.Error(), "trying to send message larger than max")
}

// reconcileLegacyWrite makes a write to the legacy object of an entry visible, or undoes it. A save writes to the
// legacy object when the entry was not in its current object, but the migration can copy the entry there before or
// after the write. Reads then return the copy, and the migration leaves two different copies in place as a conflict,
// so the write would be lost.
//
// If the current object holds no copy, the save changes it (see fenceLegacyWrite), so a migrator that read the legacy
// object before the write cannot copy the value it replaced. If it holds a copy that nothing saved since, the copy is
// replaced by the value the legacy object holds now (see refreshCopy). Either change also fails the write of a save
// that read the legacy object before this write and reconciles later.
//
// If it holds a value another writer saved to the copy, the write is ordered before that save, and it is removed from
// the legacy object: a conditional save then fails as if it had read the saved value. A write that a later write to the
// legacy object replaced is left to that write.
func (c *APIServerClient) reconcileLegacyWrite(ctx context.Context, id resources.ID, written ucpv1alpha1.ResourceEntry, conditional bool) error {
	currentKey := runtimeclient.ObjectKey{Namespace: c.namespace, Name: resourceName(id)}
	for range RetryCount {
		current := ucpv1alpha1.Resource{}
		err := c.get(ctx, currentKey, &current)
		exists := err == nil
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}

		var index *int
		record := migrationRecord{}
		if exists {
			index = findIndex(&current, id)
			if record, _, err = migrationRecordOf(&current, id); err != nil {
				return err
			}
		}

		switch {
		case index == nil:
			// There is no copy, but a migrator may be about to write one of the replaced value.
			err = c.fenceLegacyWrite(ctx, &current, exists, id)
		case isCopy(record, current.Entries[*index]):
			err = c.refreshCopy(ctx, &current, *index, id, record)
		case sameEntry(current.Entries[*index], written):
			// Another writer saved the written value to the copy.
			return nil
		default:
			removed, err := c.removeLegacyWrite(ctx, id, written)
			if err != nil {
				return err
			} else if removed && conditional {
				return &database.ErrConcurrency{}
			}

			return nil
		}

		if isRetryable(err) || apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return err
		}

		return nil
	}

	return &database.ErrConcurrency{}
}

// removeLegacyWrite removes written from the legacy object of id, and reports whether it did. It leaves an entry that
// was written or removed since.
func (c *APIServerClient) removeLegacyWrite(ctx context.Context, id resources.ID, written ucpv1alpha1.ResourceEntry) (bool, error) {
	legacyKey := runtimeclient.ObjectKey{Namespace: c.namespace, Name: legacyResourceName(id)}
	for range RetryCount {
		legacy := ucpv1alpha1.Resource{}
		err := c.get(ctx, legacyKey, &legacy)
		if apierrors.IsNotFound(err) {
			return false, nil
		} else if err != nil {
			return false, err
		}

		index := findIndex(&legacy, id)
		if index == nil || legacy.Entries[*index].ETag != written.ETag {
			return false, nil
		}

		err = c.removeEntry(ctx, &legacy, *index)
		if isRetryable(err) || apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			return false, err
		}

		return true, nil
	}

	return false, &database.ErrConcurrency{}
}

// transientBackoff is the backoff used to retry reads that fail with a transient API server error.
var transientBackoff = wait.Backoff{Duration: 200 * time.Millisecond, Factor: 2, Steps: 5}

// isTransient reports whether err is a temporary API server failure (for example a 503 while the
// API server or an aggregated API is briefly unavailable) that is safe to retry.
func isTransient(err error) bool {
	return apierrors.IsServiceUnavailable(err) || apierrors.IsServerTimeout(err) || apierrors.IsTimeout(err) || apierrors.IsTooManyRequests(err)
}

// get reads an object and retries when the API server returns a transient error.
func (c *APIServerClient) get(ctx context.Context, key runtimeclient.ObjectKey, obj runtimeclient.Object) error {
	return retryRead(ctx, "get", key.Name, func() error {
		return c.client.Get(ctx, key, obj)
	})
}

// list lists objects and retries when the API server returns a transient error.
func (c *APIServerClient) list(ctx context.Context, list runtimeclient.ObjectList, opts ...runtimeclient.ListOption) error {
	return retryRead(ctx, "list", "", func() error {
		return c.client.List(ctx, list, opts...)
	})
}

// retryRead runs a read-only API server call, retrying transient errors with transientBackoff. It
// stops waiting as soon as ctx is cancelled and returns the last API error.
func retryRead(ctx context.Context, op string, name string, read func() error) error {
	backoff := transientBackoff
	for {
		err := read()
		if err == nil || !isTransient(err) || backoff.Steps <= 1 {
			return err
		}

		delay := backoff.Step()
		ucplog.FromContextOrDiscard(ctx).Info("Retrying Kubernetes read after transient error", "operation", op, "name", name, "delay", delay.String(), "error", err.Error())

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
	}
}
func (c *APIServerClient) doWithRetry(action func() (bool, error)) error {
	for range RetryCount {
		retryable, err := action()
		if err != nil && !retryable {
			return err
		}

		if err == nil {
			return nil
		}

		// Error was retryable.
	}

	// If we get here then we ran out of retries.
	return &database.ErrConcurrency{}
}

// synchronize is used for testing concurrency behavior. The client can be configured by tests to pause between reading and writing
// allowing the test to modify the underlying resources. This is how we test optimistic concurrency failures.
func (c *APIServerClient) synchronize() {
	if c.readyChan != nil {
		c.readyChan <- struct{}{}
	}

	if c.waitChan != nil {
		<-c.waitChan
	}
}

func normalizeName(name string) string {
	sb := strings.Builder{}
	for _, ch := range name {
		// Since this store uses . (dot) as a separator of the key, it converts dot character to hex code.
		if unicode.IsDigit(ch) || unicode.IsLetter(ch) || ch == '-' {
			sb.WriteRune(unicode.ToLower(ch))
		} else {
			sb.WriteString(fmt.Sprintf("x%02x", ch))
		}
	}

	return sb.String()
}

func resourceName(id resources.ID) string {
	return makeResourceName(id, hashutil.Hex([]byte(strings.ToLower(id.String()))))
}

// legacyResourceName computes the Kubernetes object name using the legacy SHA-1 hash.
//
// SHA-1 is retained only to locate resources written by older versions of Radius during the
// migration to SHA-256. Use resourceName for new values. See
// https://github.com/radius-project/radius/issues/8084.
func legacyResourceName(id resources.ID) string {
	return makeResourceName(id, hashutil.LegacyHex([]byte(strings.ToLower(id.String()))))
}

// makeResourceName builds the Kubernetes object name from the resource ID and a hex hash of the ID.
//
// The kubernetes resource names we use are built according to the following format:
//
//	resource.<resource name>.<id hash> (for a resource)
//	scope.<resource name>.<id hash> (for a scope)
func makeResourceName(id resources.ID, hash string) string {
	// The hash is truncated to 40 hex characters (the width of the legacy SHA-1 hash) so the name
	// continues to fit within the 253-character Kubernetes object name limit.
	const hashLength = 40
	if len(hash) > hashLength {
		hash = hash[:hashLength]
	}

	prefix := database.UCPResourcePrefix
	if id.IsScope() {
		prefix = database.UCPScopePrefix
	}

	normalizedName := normalizeName(id.Name())
	// 211 = 253 (max length of Kubernetes Object name) - 40 (hex hash length) - 2 (dot separators)
	maxResourceNameLen := 211 - len(prefix)
	if len(normalizedName) >= maxResourceNameLen {
		normalizedName = normalizedName[:maxResourceNameLen]
	}

	// example: resource.resource1.ec291e26078b7ea8a74abfac82530005a0ecbf15
	return fmt.Sprintf("%s.%s.%s", prefix, normalizedName, hash)
}

// getResourceWithFallback reads the Kubernetes Resource object that stores id, preferring the
// current (SHA-256) entry and falling back to the legacy (SHA-1) entry written by older versions
// of Radius. If neither object contains id, it retains the current object when present, so a new
// entry can share its collision bucket. The returned error is NotFound only if neither object exists. See
// https://github.com/radius-project/radius/issues/8084.
func (c *APIServerClient) getResourceWithFallback(ctx context.Context, id resources.ID, resource *ucpv1alpha1.Resource) error {
	currentKey := runtimeclient.ObjectKey{Namespace: c.namespace, Name: resourceName(id)}
	currentErr := c.get(ctx, currentKey, resource)
	if currentErr != nil && !apierrors.IsNotFound(currentErr) {
		return currentErr
	}
	if currentErr == nil && findIndex(resource, id) != nil {
		return nil
	}

	legacy := ucpv1alpha1.Resource{}
	legacyErr := c.get(ctx, runtimeclient.ObjectKey{Namespace: c.namespace, Name: legacyResourceName(id)}, &legacy)
	if legacyErr != nil && !apierrors.IsNotFound(legacyErr) {
		return legacyErr
	}
	if legacyErr == nil && findIndex(&legacy, id) != nil {
		*resource = legacy
		return nil
	}

	// The migration may have moved the entry from the legacy object to the current object between the two reads. It
	// writes the current copy before it removes the legacy copy, so one more read of the current object finds it.
	recheck := ucpv1alpha1.Resource{}
	recheckErr := c.get(ctx, currentKey, &recheck)
	if recheckErr != nil && !apierrors.IsNotFound(recheckErr) {
		return recheckErr
	}
	if recheckErr == nil {
		*resource = recheck
		return nil
	}
	if legacyErr == nil {
		*resource = legacy
	}

	return legacyErr
}

// getResourceForSave reads the Kubernetes Resource object that should store id for a write. It
// prefers the current (SHA-256) name, but falls back to the legacy (SHA-1) name when id's entry
// already exists there so existing data is updated in place rather than duplicated. New resources
// are created under the current name. It returns the name to operate under, the object (empty if it
// does not exist), and whether the object already exists. See
// https://github.com/radius-project/radius/issues/8084.
func (c *APIServerClient) getResourceForSave(ctx context.Context, id resources.ID) (string, ucpv1alpha1.Resource, bool, error) {
	current := resourceName(id)
	resource := ucpv1alpha1.Resource{}
	err := c.getResourceWithFallback(ctx, id, &resource)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", ucpv1alpha1.Resource{}, false, err
	}

	if err == nil && (resource.Name == current || findIndex(&resource, id) != nil) {
		return resource.Name, resource, true, nil
	}

	return current, ucpv1alpha1.Resource{}, false, nil
}

func assignLabels(resource *ucpv1alpha1.Resource) labels.Set {
	set := labels.Set{}
	for _, entry := range resource.Entries {
		// It's ok to ignore errors here because we've already validated this data. We don't expect this to happen
		// unless someone manually tampers with our data.
		id, err := resources.Parse(entry.ID)
		if err != nil {
			continue
		}

		prefix, rootScope, _, resourceType := databaseutil.ExtractStorageParts(id)
		set[LabelKind] = prefix

		// We need to take apart the root scope so we can turn it into key-value-pairs.
		parsedRootScope, err := resources.Parse(rootScope)
		if err != nil {
			continue
		}
		for _, scope := range parsedRootScope.ScopeSegments() {
			key := fmt.Sprintf(LabelScopeFormat, strings.ToLower(strings.ReplaceAll(scope.Type, resources.SegmentSeparator, "-")))
			value := strings.ToLower(scope.Name)

			existing, ok := set[key]
			if ok && existing != value {
				value = LabelValueMultiple
			}

			set[key] = value
		}

		// '/' is not valid in a label values, so we use '_'
		value := strings.ToLower(strings.ReplaceAll(resourceType, resources.SegmentSeparator, "_"))
		existing, ok := set[LabelResourceType]
		if ok && existing != value {
			value = LabelValueMultiple
		}

		set[LabelResourceType] = value
	}

	return set
}

func createLabelSelector(query database.Query) (labels.Selector, error) {
	id, err := resources.Parse(query.RootScope)
	if err != nil {
		return nil, err
	}

	selector := labels.NewSelector()
	if query.IsScopeQuery {
		requirement, err := labels.NewRequirement(LabelKind, selection.Equals, []string{databaseutil.ScopePrefix})
		if err != nil {
			return nil, err
		}

		selector = selector.Add(*requirement)
	} else {
		requirement, err := labels.NewRequirement(LabelKind, selection.Equals, []string{databaseutil.ResourcePrefix})
		if err != nil {
			return nil, err
		}

		selector = selector.Add(*requirement)
	}

	for _, scope := range id.ScopeSegments() {
		key := fmt.Sprintf(LabelScopeFormat, strings.ToLower(strings.ReplaceAll(scope.Type, resources.SegmentSeparator, "-")))
		value := strings.ToLower(scope.Name)

		requirement, err := labels.NewRequirement(key, selection.In, []string{value, LabelValueMultiple})
		if err != nil {
			return nil, err
		}

		selector = selector.Add(*requirement)
	}

	if query.ResourceType != "" {
		value := strings.ToLower(strings.ReplaceAll(query.ResourceType, resources.SegmentSeparator, "_"))
		requirement, err := labels.NewRequirement(LabelResourceType, selection.In, []string{value, LabelValueMultiple})
		if err != nil {
			return nil, err
		}

		selector = selector.Add(*requirement)
	}

	return selector, nil
}

func findIndex(resource *ucpv1alpha1.Resource, id resources.ID) *int {
	for i, entry := range resource.Entries {
		if strings.EqualFold(entry.ID, id.String()) {
			index := i
			return &index
		}
	}

	return nil
}

func readEntry(entry *ucpv1alpha1.ResourceEntry) (*database.Object, error) {
	var data any
	err := json.Unmarshal(entry.Data.Raw, &data)
	if err != nil {
		return nil, err
	}

	obj := database.Object{
		ID:   entry.ID,
		ETag: entry.ETag,
		Data: data,
	}

	return &obj, nil
}

func read(resource *ucpv1alpha1.Resource, id resources.ID) (*database.Object, error) {
	for _, entry := range resource.Entries {
		if strings.EqualFold(entry.ID, id.String()) {
			return readEntry(&entry)
		}
	}

	return nil, nil
}

func convert(obj *database.Object) (*ucpv1alpha1.ResourceEntry, error) {
	raw, err := json.Marshal(obj.Data)
	if err != nil {
		return nil, err
	}

	resource := ucpv1alpha1.ResourceEntry{
		ID:   obj.ID,
		ETag: etag.NewVersion(raw), // Don't trust the ETag on the object; every write gets a fresh version.
		Data: &runtime.RawExtension{Raw: raw},
	}

	return &resource, nil
}
