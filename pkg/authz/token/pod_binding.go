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

package token

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"github.com/radius-project/radius/pkg/authz"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PodBinding is the pod named by a verified, pod-bound projected ServiceAccount token.
// The Kubernetes token issuer sets it; the caller cannot assert it.
type PodBinding struct {
	Name string
	UID  string
}

// VerifyPodBound verifies token like Verify and also requires the
// kubernetes.io.pod claim of a pod-bound projected token and returns that pod.
// Routes that need the caller's current pod use it.
func (v *Verifier) VerifyPodBound(ctx context.Context, token string) (authz.Identity, PodBinding, error) {
	claims, err := v.verifiedClaims(ctx, token)
	if err != nil {
		return authz.Identity{}, PodBinding{}, err
	}
	id, err := v.identity(claims)
	if err != nil {
		return authz.Identity{}, PodBinding{}, err
	}
	pod, err := podBinding(claims.Kubernetes.Pod)
	if err != nil {
		return authz.Identity{}, PodBinding{}, err
	}
	if v.pods != nil {
		if err := v.checkPod(ctx, pod); err != nil {
			return authz.Identity{}, PodBinding{}, err
		}
	}
	return id, pod, nil
}

// VerifyRequestPodBound is VerifyRequest for pod-bound tokens.
func (v *Verifier) VerifyRequestPodBound(r *http.Request) (authz.Identity, PodBinding, error) {
	if _, err := v.current(); err != nil {
		return authz.Identity{}, PodBinding{}, err
	}
	token, err := BearerToken(r)
	if err != nil {
		return authz.Identity{}, PodBinding{}, err
	}
	return v.VerifyPodBound(r.Context(), token)
}

func podBinding(raw json.RawMessage) (PodBinding, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return PodBinding{}, invalid("token is not bound to a pod", nil)
	}
	var pod struct {
		Name *string `json:"name"`
		UID  *string `json:"uid"`
	}
	if err := json.Unmarshal(raw, &pod); err != nil || pod.Name == nil || pod.UID == nil {
		return PodBinding{}, invalid("token has an invalid pod claim", nil)
	}
	id, err := uuid.Parse(*pod.UID)
	if err != nil || id == uuid.Nil || id.String() != *pod.UID ||
		len(validation.IsDNS1123Subdomain(*pod.Name)) != 0 {
		return PodBinding{}, invalid("token has an invalid pod claim", nil)
	}
	return PodBinding{Name: *pod.Name, UID: *pod.UID}, nil
}
