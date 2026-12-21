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

// Package cloudresource is UCP's cloud-neutral core for resources a cloud's own API owns, such as GCP buckets and
// Pub/Sub topics. A template deploys each one by alias, under a UCP resource ID such as
// /planes/gcp/gcp/projects/contoso-dev/locations/us-central1/providers/GCP.Storage/Bucket/uploads. The core keeps a
// record per alias (Record), checks its owner, compares a deploy with the last one, fingerprints write-only values,
// starts each operation through the cloud's Handler, and finishes it in an async worker that survives a UCP restart.
//
// A cloud plugs in by providing a Plane (its scope segments and its Registry of handlers) and a Handler per resource
// type. The Handler contract follows AWS native handlers (pkg/ucp/aws/native): Create, Update, and Delete start an
// operation and return, Progress polls it, NotReady, Failure, and ErrNotFound mean the same, and the recovery
// strategies are the same. Handlers take a Scope instead of an AWS region.
package cloudresource
