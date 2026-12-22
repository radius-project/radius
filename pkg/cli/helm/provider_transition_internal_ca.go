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

package helm

import (
	"context"
	"errors"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// currentInternalCA returns the digest of the one CA that consumers of the radius provider must trust.
// A CA journal with an internal plane is authoritative. Without one, the chart publishes the ConfigMap
// radius-mtls-ca only after a lifecycle or for BYO modes; a selfSigned install trusts its signer Secret.
func (s *rotationStore) currentInternalCA(ctx context.Context) (string, error) {
	var bundle []byte
	journal, err := s.kube.CoreV1().ConfigMaps(s.namespace).Get(ctx, rotationJournalName, metav1.GetOptions{})
	switch {
	case err == nil:
		state, err := decodeCertificateLifecycle(journal, s.namespace, s.release, s.now())
		if err != nil {
			return "", fmt.Errorf("cannot read the internal CA: %w", err)
		}
		if plane, found := state.Planes["internal"]; found {
			bundle = plane.NewCA
		}
	case !apierrors.IsNotFound(err):
		return "", fmt.Errorf("cannot read the internal CA: %w", err)
	}
	if bundle == nil {
		source, err := s.kube.CoreV1().ConfigMaps(s.namespace).Get(ctx, "radius-mtls-ca", metav1.GetOptions{})
		switch {
		case err == nil:
			bundle = []byte(source.Data[caCertificateKey])
		case !apierrors.IsNotFound(err):
			return "", fmt.Errorf("cannot read the internal CA: %w", err)
		default:
			signer, err := s.kube.CoreV1().Secrets(s.namespace).Get(ctx, "radius-ca", metav1.GetOptions{})
			if err != nil {
				return "", fmt.Errorf("cannot read the internal CA: %w", err)
			}
			if signer.Annotations["cert-manager.io/certificate-name"] != "radius-ca" {
				return "", errors.New("the internal CA Secret radius-ca was not issued by the Certificate radius-ca")
			}
			bundle = signer.Data[caCertificateKey]
		}
	}
	_, hashes, err := rotationHistoricalDigest(bundle)
	if err != nil || len(hashes) != 1 {
		return "", errors.New("the internal CA source must hold exactly one CA outside a rotation")
	}
	return hashes[0], ctx.Err()
}
