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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCurrentInternalCA(t *testing.T) {
	t.Parallel()
	signer := newTestCA(t, "radius-ca")
	published := newTestCA(t, "published")
	for _, tt := range []struct {
		name string
		// journal starts from a completed CA lifecycle instead of an empty store.
		journal bool
		// signerFor names the Certificate that issued the radius-ca Secret; empty means no Secret.
		signerFor string
		published bool
		// want is "signer", "published" or "journal"; empty expects a refusal.
		want string
	}{
		{name: "selfSigned signer without a journal", signerFor: "radius-ca", want: "signer"},
		{name: "published ConfigMap wins over the signer", signerFor: "radius-ca", published: true, want: "published"},
		{name: "journal source wins", journal: true, signerFor: "radius-ca", published: true, want: "journal"},
		{name: "signer from another Certificate", signerFor: "other"},
		{name: "no source"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store, wants := bootstrapStoreFixture(t), map[string][]byte{"signer": signer.pem, "published": published.pem}
			if tt.journal {
				w := completedLifecycleFixture(t)
				store, wants["journal"] = w.store, w.state.Planes["internal"].NewCA
			}
			kube := store.kube.CoreV1()
			if tt.signerFor != "" {
				_, err := kube.Secrets(store.namespace).Create(t.Context(), &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: "radius-ca", Namespace: store.namespace,
						Annotations: map[string]string{"cert-manager.io/certificate-name": tt.signerFor}},
					Data: map[string][]byte{caCertificateKey: signer.pem}}, metav1.CreateOptions{})
				require.NoError(t, err)
			}
			if tt.published {
				// The journal fixture already has the source ConfigMap; replace its CA.
				source, err := kube.ConfigMaps(store.namespace).Get(t.Context(), "radius-mtls-ca", metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					source, err = kube.ConfigMaps(store.namespace).Create(t.Context(), &corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{Name: "radius-mtls-ca", Namespace: store.namespace}}, metav1.CreateOptions{})
				}
				require.NoError(t, err)
				if source.Data == nil {
					source.Data = map[string]string{}
				}
				source.Data[caCertificateKey] = string(published.pem)
				_, err = kube.ConfigMaps(store.namespace).Update(t.Context(), source, metav1.UpdateOptions{})
				require.NoError(t, err)
			}
			ca, err := store.currentInternalCA(t.Context())
			if tt.want == "" {
				require.ErrorContains(t, err, "internal CA")
				return
			}
			require.NoError(t, err)
			require.Equal(t, caFingerprint(t, wants[tt.want]), ca)
		})
	}
}
