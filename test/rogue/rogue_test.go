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

package rogue

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/radius-project/radius/test/rogue/rogueclient"
)

func Test_ClientArgs(t *testing.T) {
	t.Parallel()

	base := []string{clientBinary, "request", "--max-time", "30s"}
	with := func(args ...string) []string {
		return append(append([]string{}, base...), args...)
	}

	tests := []struct {
		name    string
		req     Request
		hasTLS  bool
		want    []string
		wantErr string
	}{
		{
			name: "defaults to GET",
			req:  Request{URL: "http://applications-rp.radius-system:5443/apis"},
			want: with("-X", "GET", "http://applications-rp.radius-system:5443/apis"),
		},
		{
			name: "headers are sorted and body is sent raw",
			req: Request{
				Method:  "PUT",
				URL:     "http://x/y",
				Headers: map[string]string{"x-remote-user": "admin", "Content-Type": "application/json"},
				Body:    `{"a":"$b"}`,
			},
			want: with(
				"-X", "PUT",
				"-H", "Content-Type: application/json",
				"-H", "x-remote-user: admin",
				"--data", `{"a":"$b"}`,
				"http://x/y"),
		},
		{
			name:   "client certificate and CA from the mounted secret",
			req:    Request{URL: "https://ucp.radius-system/apis", ClientCert: true, CACert: true},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--cert", TLSMountPath+"/tls.crt",
				"--key", TLSMountPath+"/tls.key",
				"--cacert", TLSMountPath+"/ca.crt",
				"https://ucp.radius-system/apis"),
		},
		{
			name: "insecure skips server verification",
			req:  Request{URL: "https://x", Insecure: true},
			want: with("-X", "GET", "-k", "https://x"),
		},
		{
			name:   "Radius client transport for a receiver",
			req:    Request{URL: "https://applications-rp.radius-system.svc:5443/", Receiver: "applications-rp", ReceiverNamespace: "radius-system"},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--radius-receiver", "applications-rp",
				"--radius-dir", TLSMountPath,
				"--radius-namespace", "radius-system",
				"https://applications-rp.radius-system.svc:5443/"),
		},
		{
			name:   "Radius client transport with a trust domain",
			req:    Request{URL: "https://x", Receiver: "ucp", ReceiverNamespace: "ns", TrustDomain: "example.org"},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--radius-receiver", "ucp",
				"--radius-dir", TLSMountPath,
				"--radius-namespace", "ns",
				"--radius-trust-domain", "example.org",
				"https://x"),
		},
		{
			name:   "Radius client transport with a token directory",
			req:    Request{URL: "https://x", Receiver: "applications-rp", ReceiverNamespace: "ns", TokenDirectory: "wrong-caller"},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--radius-receiver", "applications-rp",
				"--radius-dir", TLSMountPath,
				"--radius-namespace", "ns",
				"--radius-token-dir", TLSMountPath+"/wrong-caller",
				"https://x"),
		},
		{
			name:   "Radius client transport with the external TLS provider",
			req:    Request{URL: "http://x", Receiver: "ucp", ReceiverNamespace: "ns", TLSProvider: "external"},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--radius-receiver", "ucp",
				"--radius-dir", TLSMountPath,
				"--radius-namespace", "ns",
				"--radius-tls-provider", "external",
				"http://x"),
		},
		{
			name:   "external TLS provider with a configured authority",
			req:    Request{URL: "http://x", Receiver: "ucp", ReceiverNamespace: "ns", TLSProvider: "external", Authority: "y:1"},
			hasTLS: true,
			want: with(
				"-X", "GET",
				"--radius-receiver", "ucp",
				"--radius-dir", TLSMountPath,
				"--radius-namespace", "ns",
				"--radius-tls-provider", "external",
				"--radius-authority", "y:1",
				"http://x"),
		},
		{
			name:    "authority requires a TLS provider",
			req:     Request{URL: "http://x", Receiver: "ucp", ReceiverNamespace: "ns", Authority: "y:1"},
			hasTLS:  true,
			wantErr: "Authority requires TLSProvider",
		},
		{
			name:    "TLS provider requires a receiver",
			req:     Request{URL: "https://x", Insecure: true, TLSProvider: "external"},
			wantErr: "TLSProvider requires Receiver",
		},
		{
			name:    "token directory requires a receiver",
			req:     Request{URL: "https://x", Insecure: true, TokenDirectory: "tokens"},
			wantErr: "TokenDirectory requires Receiver",
		},
		{
			name:    "token directory must stay under the mount",
			req:     Request{URL: "https://x", Receiver: "ucp", ReceiverNamespace: "ns", TokenDirectory: "../etc"},
			hasTLS:  true,
			wantErr: "relative path under TLSMountPath",
		},
		{
			name:    "receiver requires a TLS secret",
			req:     Request{URL: "https://x", Receiver: "ucp", ReceiverNamespace: "ns"},
			wantErr: "TLSSecretName",
		},
		{
			name:    "receiver requires a namespace",
			req:     Request{URL: "https://x", Receiver: "ucp"},
			hasTLS:  true,
			wantErr: "ReceiverNamespace",
		},
		{
			name:    "receiver cannot skip verification",
			req:     Request{URL: "https://x", Receiver: "ucp", ReceiverNamespace: "ns", Insecure: true},
			hasTLS:  true,
			wantErr: "cannot be combined",
		},
		{
			name:    "URL is required",
			req:     Request{},
			wantErr: "URL is required",
		},
		{
			name:    "client certificate requires a TLS secret",
			req:     Request{URL: "https://x", ClientCert: true},
			wantErr: "TLSSecretName",
		},
		{
			name:    "CA certificate requires a TLS secret",
			req:     Request{URL: "https://x", CACert: true},
			wantErr: "TLSSecretName",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := clientArgs(tt.req, tt.hasTLS)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// Test_ClientArgs_RejectsCredentials checks that a token can never be placed on the
// rogue-client command line, which is sent in the pods/exec URL, and that the error does
// not echo it.
func Test_ClientArgs_RejectsCredentials(t *testing.T) {
	t.Parallel()
	const sentinel = "rogue-test-sentinel-token"
	for _, name := range []string{"Authorization", "authorization", "AUTHORIZATION"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, req := range []Request{
				{URL: "https://x", Insecure: true, Headers: map[string]string{name: "Bearer " + sentinel}},
				{URL: "https://x", Receiver: "ucp", ReceiverNamespace: "ns", Headers: map[string]string{name: "Bearer " + sentinel}},
			} {
				args, err := clientArgs(req, true)
				require.ErrorContains(t, err, "Authorization headers are not allowed")
				require.NotContains(t, err.Error(), sentinel)
				require.Nil(t, args)
			}
		})
	}
}

// Test_ExecURL_HasNoToken checks that a request that sends a token from a mounted file puts
// only the token's path, never the token, in the pods/exec URL.
func Test_ExecURL_HasNoToken(t *testing.T) {
	t.Parallel()
	const sentinel = "rogue-test-sentinel-token"
	k8s, err := kubernetes.NewForConfig(&rest.Config{Host: "https://example.invalid"})
	require.NoError(t, err)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "authz-boundary-x", Name: "rogue"}}

	args, err := clientArgs(Request{
		URL:               "https://applications-rp.radius-system.svc:5443/",
		Receiver:          "applications-rp",
		ReceiverNamespace: "radius-system",
		TokenDirectory:    "allowed",
	}, true)
	require.NoError(t, err)
	u := execURL(k8s, pod, args)

	require.Equal(t, "/api/v1/namespaces/authz-boundary-x/pods/rogue/exec", u.Path)
	require.Equal(t, args, u.Query()["command"])
	require.Contains(t, u.Query()["command"], TLSMountPath+"/allowed")
	for _, arg := range args {
		require.NotContains(t, arg, sentinel)
		require.NotContains(t, strings.ToLower(arg), "authorization")
		require.NotContains(t, strings.ToLower(arg), "bearer")
	}
	require.NotContains(t, u.String(), sentinel)
}

func Test_ParseOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		stdout     string
		wantStatus int
		wantBody   string
		wantErr    bool
	}{
		{
			name:       "status and body",
			stdout:     `{"value":[]}` + rogueclient.StatusMarker + "200",
			wantStatus: 200,
			wantBody:   `{"value":[]}`,
		},
		{
			name:       "empty body",
			stdout:     rogueclient.StatusMarker + "401",
			wantStatus: 401,
		},
		{
			name:       "body containing newlines",
			stdout:     "line1\nline2\n" + rogueclient.StatusMarker + "403\n",
			wantStatus: 403,
			wantBody:   "line1\nline2\n",
		},
		{
			name:       "no HTTP response",
			stdout:     rogueclient.StatusMarker + "0",
			wantStatus: 0,
		},
		{
			name:    "missing marker",
			stdout:  "partial output",
			wantErr: true,
		},
		{
			name:    "non-numeric status",
			stdout:  rogueclient.StatusMarker + "abc",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			status, body, err := parseOutput(tt.stdout)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantStatus, status)
			require.Equal(t, tt.wantBody, body)
		})
	}
}

func Test_DefaultImage(t *testing.T) {
	t.Run("uses the test registry and tag", func(t *testing.T) {
		t.Setenv("DOCKER_REGISTRY", "radius-registry:5000")
		t.Setenv("REL_VERSION", "pr-123")
		require.Equal(t, "radius-registry:5000/rogue-client:pr-123", DefaultImage())
		require.Equal(t, DefaultImage(), newPod(Options{Namespace: "ns"}).Spec.Containers[0].Image)
	})

	t.Run("defaults to the local test tag", func(t *testing.T) {
		t.Setenv("DOCKER_REGISTRY", "")
		t.Setenv("REL_VERSION", "")
		require.Equal(t, "ghcr.io/radius-project/rogue-client:test-local", DefaultImage())
	})
}

func Test_NewPod(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()

		pod := newPod(Options{Namespace: "rogue-ns", Image: "registry/rogue-client:tag"})

		require.Equal(t, "rogue-ns", pod.Namespace)
		require.Equal(t, podNamePrefix, pod.GenerateName)
		require.Equal(t, labelValue, pod.Labels[labelKey])
		require.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
		require.False(t, *pod.Spec.AutomountServiceAccountToken)
		require.Len(t, pod.Spec.Containers, 1)
		require.Empty(t, pod.Spec.Volumes)

		container := pod.Spec.Containers[0]
		require.Equal(t, "registry/rogue-client:tag", container.Image)
		require.Equal(t, []string{clientBinary, "idle"}, container.Command)
		require.True(t, *container.SecurityContext.RunAsNonRoot)
		require.Equal(t, int64(65532), *container.SecurityContext.RunAsUser)
		require.True(t, *container.SecurityContext.ReadOnlyRootFilesystem)
		require.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
		require.Equal(t, []corev1.Capability{"ALL"}, container.SecurityContext.Capabilities.Drop)
		require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, container.SecurityContext.SeccompProfile.Type)
		require.Empty(t, container.VolumeMounts)
	})

	t.Run("custom image and TLS secret", func(t *testing.T) {
		t.Parallel()

		pod := newPod(Options{Namespace: "ns", Image: "example.com/rogue:1", TLSSecretName: "ucp-tls"})

		container := pod.Spec.Containers[0]
		require.Equal(t, "example.com/rogue:1", container.Image)
		require.Len(t, pod.Spec.Volumes, 1)
		require.Equal(t, "ucp-tls", pod.Spec.Volumes[0].Secret.SecretName)
		require.Len(t, container.VolumeMounts, 1)
		require.Equal(t, TLSMountPath, container.VolumeMounts[0].MountPath)
		require.True(t, container.VolumeMounts[0].ReadOnly)
		require.Equal(t, pod.Spec.Volumes[0].Name, container.VolumeMounts[0].Name)
		require.Empty(t, pod.Spec.Volumes[0].Secret.Items)
	})

	t.Run("TLS secret items", func(t *testing.T) {
		t.Parallel()

		items := []corev1.KeyToPath{{Key: "token", Path: "tokens/ucp/token"}}
		pod := newPod(Options{Namespace: "ns", TLSSecretName: "identity", TLSSecretItems: items})
		require.Equal(t, items, pod.Spec.Volumes[0].Secret.Items)
	})
}

func Test_PodWaitingState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{
			name: "waiting container includes reason and message",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull", Message: "pull denied"}},
					}},
				},
			},
			want: `container "rogue" is waiting: ErrImagePull: pull denied`,
		},
		{
			name: "waiting init container is reported first",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					InitContainerStatuses: []corev1.ContainerStatus{{
						Name:  "init",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError"}},
					}},
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
					}},
				},
			},
			want: `init container "init" is waiting: CreateContainerConfigError`,
		},
		{
			name: "empty when no container is waiting",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, podWaitingState(tt.pod))
		})
	}
}

func Test_PodStartFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pod     *corev1.Pod
		wantErr string
	}{
		{
			name: "image pull is fatal",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "pull denied"}},
					}},
				},
			},
			wantErr: `container "rogue" is waiting: ImagePullBackOff: pull denied`,
		},
		{
			name: "missing secret is fatal",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: "secret not found"}},
					}},
				},
			},
			wantErr: `container "rogue" is waiting: CreateContainerConfigError: secret not found`,
		},
		{
			name: "container creating is not fatal",
			pod: &corev1.Pod{
				Status: corev1.PodStatus{
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  "rogue",
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
					}},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := podStartFailure(tt.pod)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
