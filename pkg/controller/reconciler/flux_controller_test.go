/*
Copyright 2024 The Radius Authors.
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

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/radius-project/radius/pkg/cli/bicep"
	"github.com/radius-project/radius/pkg/cli/filesystem"
	"github.com/radius-project/radius/pkg/cli/output"
	radappiov1alpha3 "github.com/radius-project/radius/pkg/controller/api/radapp.io/v1alpha3"
	sdkclients "github.com/radius-project/radius/pkg/sdk/clients"
	"github.com/stretchr/testify/require"
	gomock "go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	k8sclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	crconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func TestFluxSecretReferencesRealCompiler(t *testing.T) {
	binary, err := exec.LookPath("bicep")
	if err != nil {
		t.Skip("Bicep is required for the compiler integration check")
	}
	t.Setenv("BICEP", binary)
	s := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(s))
	require.NoError(t, radappiov1alpha3.AddToScheme(s))
	require.NoError(t, sourcev1.AddToScheme(s))
	repository := makeGitRepository(types.NamespacedName{Name: "central-source", Namespace: "flux-system"}, "https://example.test/repo")
	repository.Status.Artifact = &meta.Artifact{URL: "https://example.test/artifact", Digest: "digest", Revision: "revision"}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(&repository).
		WithStatusSubresource(&radappiov1alpha3.DeploymentTemplate{}).
		WithIndex(&radappiov1alpha3.DeploymentTemplate{}, deploymentTemplateRepositoryField, deploymentTemplateRepositoryIndexer).Build()
	fetcher := NewMockArchiveFetcher(gomock.NewController(t))
	fetcher.EXPECT().Fetch(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(_, _, directory string) error {
		files := map[string]string{
			"radius-gitops-config.yaml": "config:\n  - name: app.bicep\n    params: app.bicepparam\n    namespace: app\n",
			"app.bicep":                 "@secure()\nparam password string\nparam application string\n",
			"app.bicepparam":            "using './app.bicep'\nparam application = 'orders'\nparam password = externalInput('radius.secretKeyRef', {name:'credentials', key:'password'})\n",
		}
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0600); err != nil {
				return err
			}
		}
		return nil
	})
	flux := &FluxController{
		Client: c, FileSystem: filesystem.NewOSFS(), ArchiveFetcher: fetcher,
		Bicep: &bicep.Impl{FileSystem: filesystem.NewOSFS(), Output: &output.MockOutput{}},
	}
	// No Secret or reader account exists during compilation and manifest generation.
	_, err = flux.Reconcile(t.Context(), ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(&repository)})
	require.NoError(t, err)
	deployment := &radappiov1alpha3.DeploymentTemplate{}
	require.NoError(t, c.Get(t.Context(), k8sclient.ObjectKey{Name: "app.bicep", Namespace: "app"}, deployment))
	require.Equal(t, map[string]string{"application": "orders"}, deployment.Spec.Parameters)
	require.Equal(t, radappiov1alpha3.SecretKeyReference{Name: "credentials", Key: "password"}, deployment.Spec.ParameterReferences["password"].SecretKeyRef)
	require.NoError(t, c.Create(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: secretReaderAccount, Namespace: "app"}}))
	require.NoError(t, c.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "app"},
		Data:       map[string][]byte{"password": []byte("resolved-secret-marker")},
	}))
	submissions := 0
	controller := &DeploymentTemplateReconciler{
		Client: c, Scheme: s, Radius: NewMockRadiusClient(), SecretInputs: resolverForTest(c),
		EventRecorder: record.NewFakeRecorder(10),
		ResourceDeploymentsClient: &inputDeploymentClient{
			put: func(_ context.Context, request sdkclients.Deployment, _ string) error {
				submissions++
				require.Equal(t, "resolved-secret-marker", request.Properties.Parameters.(map[string]map[string]string)["password"]["value"])
				return nil
			},
		},
	}
	// The coordinator persists the finalizer and initial inventory before dispatch.
	for range 3 {
		_, err = controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: k8sclient.ObjectKeyFromObject(deployment)})
		require.NoError(t, err)
	}
	require.Equal(t, 1, submissions)
	require.NoError(t, c.Get(t.Context(), k8sclient.ObjectKeyFromObject(deployment), deployment))
	require.NotContains(t, fmt.Sprintf("%+v", deployment), "resolved-secret-marker")
}

func Test_FluxController_Basic(t *testing.T) {
	testGitRepoName := "flux-basic-repo"
	testGitRepoURL := fmt.Sprintf("https://github.com/radius-project/%s.git", testGitRepoName)
	testGitRepoSHA := "sha256:1234"

	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	setupOpts := setupFluxControllerTestOptions{
		testGitRepoName,
		testGitRepoURL,
		testGitRepoSHA,
		mctrl,
	}

	steps := []Step{
		{
			Path: "testdata/flux-basic",
		},
	}

	runOpts := setupFluxControllerTest(t, setupOpts, steps)

	runFluxControllerTest(t, runOpts, steps)
}

func Test_FluxController_Update(t *testing.T) {
	testGitRepoName := "flux-update-repo"
	testGitRepoURL := fmt.Sprintf("https://github.com/radius-project/%s.git", testGitRepoName)
	testGitRepoSHA := "sha256:1234"

	mctrl := gomock.NewController(t)
	defer mctrl.Finish()

	setupOpts := setupFluxControllerTestOptions{
		testGitRepoName,
		testGitRepoURL,
		testGitRepoSHA,
		mctrl,
	}

	steps := []Step{
		{
			Path: "testdata/flux-update/step-1",
		},
		{
			Path: "testdata/flux-update/step-2",
		},
	}

	runOpts := setupFluxControllerTest(t, setupOpts, steps)

	runFluxControllerTest(t, runOpts, steps)
}

type Step struct {
	Path            string
	BicepFiles      []string
	BicepParamFiles []string
}

type setupFluxControllerTestOptions struct {
	testGitRepoName string
	testGitRepoURL  string
	testGitRepoSHA  string

	mctrl *gomock.Controller
}

type runFluxControllerTestOptions struct {
	testGitRepoName string
	testGitRepoURL  string
	testGitRepoSHA  string

	archiveFetcher *MockArchiveFetcher
	filesystem     *filesystem.MemMapFileSystem
	bicep          *bicep.MockInterface
	client         k8sclient.Client
}

func setupFluxControllerTest(t *testing.T, opts setupFluxControllerTestOptions, steps []Step) runFluxControllerTestOptions {
	SkipWithoutEnvironment(t)

	// Shut down the manager when the test exits.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	fs := filesystem.NewMemMapFileSystem()
	archiveFetcher := NewMockArchiveFetcher(opts.mctrl)
	bicep := bicep.NewMockInterface(opts.mctrl)

	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Scheme: scheme,
		Controller: crconfig.Controller{
			SkipNameValidation: new(true),
		},
		Metrics: server.Options{
			BindAddress: "0",
		},
		LeaderElection: false,
	})
	require.NoError(t, err)

	fluxController := &FluxController{
		Client:         mgr.GetClient(),
		FileSystem:     fs,
		Bicep:          bicep,
		ArchiveFetcher: archiveFetcher,
	}
	err = (fluxController).SetupWithManager(mgr)
	require.NoError(t, err)

	mgrCtx, mgrCancel := context.WithCancel(ctx)

	managerErr := make(chan error, 1)
	managerStopped := make(chan struct{})
	go func() {
		defer close(managerStopped)
		t.Log("Starting manager...")
		if err := mgr.Start(mgrCtx); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				managerErr <- fmt.Errorf("manager failed to start: %w", err)
			}
		}
		t.Log("Manager stopped.")
	}()

	// Cancel the manager context and wait for the manager goroutine to fully exit before the test
	// completes, so it does not leak into subsequent tests or into package teardown. The wait is
	// bounded so a manager that fails to stop fails the test instead of hanging until the global
	// `go test` timeout.
	t.Cleanup(func() {
		mgrCancel()
		waitForManagerShutdown(t, managerStopped)
	})

	t.Log("Waiting for cache to be ready")
	waitCtx, waitCancel := context.WithTimeout(ctx, 30*time.Second)
	defer waitCancel()

	err = wait.PollUntilContextTimeout(waitCtx, 100*time.Millisecond, 30*time.Second, true,
		func(pollCtx context.Context) (bool, error) {
			select {
			case err := <-managerErr:
				return false, fmt.Errorf("manager failed to start: %w", err)
			default:
				// No immediate error, check cache
			}

			if mgr.GetCache().WaitForCacheSync(pollCtx) {
				return true, nil
			}
			return false, nil
		})

	require.NoError(t, err, "timeout or error waiting for cache to be ready")
	t.Log("Cache is ready")

	var archiveFetcherCalls []any
	var bicepCalls []any
	for _, step := range steps {
		s := step // capture loop variable
		call := archiveFetcher.EXPECT().
			Fetch(opts.testGitRepoURL, opts.testGitRepoSHA, gomock.Any()).
			Return(nil).
			Times(1).
			Do(func(archiveURL, digest, dir string) {
				err := filepath.WalkDir(s.Path, func(srcPath string, info os.DirEntry, err error) error {
					if err != nil {
						return err
					}
					relPath, err := filepath.Rel(s.Path, srcPath)
					if err != nil {
						return err
					}
					dstPath := filepath.Join(dir, relPath)
					if info.IsDir() {
						return fs.MkdirAll(dstPath, 0755)
					}
					// Read contents of srcFile and write to destination.
					data, err := os.ReadFile(srcPath)
					if err != nil {
						return err
					}
					return fs.WriteFile(dstPath, data, 0644)
				})
				require.NoError(t, err)
			})

		archiveFetcherCalls = append(archiveFetcherCalls, call)

		radiusConfig, err := ParseRadiusGitOpsConfig(path.Join(s.Path, "radius-gitops-config.yaml"))
		require.NoError(t, err)
		require.NotNil(t, radiusConfig)

		for _, configEntry := range radiusConfig.Config {
			ce := configEntry // capture loop variable
			name := ce.Name
			nameBase := strings.TrimSuffix(name, path.Ext(name))
			outFile := fmt.Sprintf("%s.json", nameBase)

			bicepBuildCall := bicep.EXPECT().
				Call("build", gomock.Cond(func(s string) bool { return strings.HasSuffix(s, ce.Name) }), "--outfile", gomock.Cond(func(s string) bool { return strings.HasSuffix(s, outFile) })).
				Return(nil, nil).
				Times(1).
				Do(func(args ...string) {
					filePath := args[1]
					outFilePath := args[3]
					outFileName := filepath.Base(outFilePath)
					localFilePath := s.Path
					fileContent, err := os.ReadFile(path.Join(localFilePath, outFileName))
					require.NoError(t, err)
					err = fs.WriteFile(filePath, fileContent, 0644)
					require.NoError(t, err)
				})
			bicepCalls = append(bicepCalls, bicepBuildCall)

			if ce.Params != "" {
				bicepBuildParamsCall := bicep.EXPECT().
					Call("build-params", gomock.Any(), "--outfile", gomock.Any()).
					Return(nil, nil).
					Times(1).
					Do(func(args ...string) {
						filePath := args[1]
						outFilePath := args[3]
						outFileName := filepath.Base(outFilePath)
						localFilePath := s.Path
						fileContent, err := os.ReadFile(path.Join(localFilePath, outFileName))
						require.NoError(t, err)
						err = fs.WriteFile(filePath, fileContent, 0644)
						require.NoError(t, err)
					})
				bicepCalls = append(bicepCalls, bicepBuildParamsCall)
			}
		}
	}
	gomock.InOrder(archiveFetcherCalls...)
	gomock.InOrder(bicepCalls...)

	return runFluxControllerTestOptions{
		testGitRepoName: opts.testGitRepoName,
		testGitRepoURL:  opts.testGitRepoURL,
		testGitRepoSHA:  opts.testGitRepoSHA,

		archiveFetcher: archiveFetcher,
		filesystem:     fs,
		bicep:          bicep,
		client:         mgr.GetClient(),
	}
}

func runFluxControllerTest(t *testing.T, opts runFluxControllerTestOptions, steps []Step) {
	ctx := t.Context()

	// Track namespaces created during the test for cleanup
	namespacesToCleanup := make(map[string]bool)
	defer func() {
		// Clean up namespaces at the end of the test using fresh context
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second) //nolint:usetesting
		defer cancel()

		for ns := range namespacesToCleanup {
			t.Logf("Cleaning up namespace: %s", ns)
			namespace := &corev1.Namespace{
				Name: ns,
			}
			err := opts.client.Delete(cleanupCtx, namespace)
			if err != nil && k8sclient.IgnoreNotFound(err) != nil {
				t.Logf("Failed to delete namespace %s: %v", ns, err)
			}
		}
	}()

	for stepIndex, step := range steps {
		stepNumber := stepIndex + 1
		radiusConfig, err := ParseRadiusGitOpsConfig(path.Join(step.Path, "radius-gitops-config.yaml"))
		require.NoError(t, err)
		require.NotNil(t, radiusConfig)

		for _, configEntry := range radiusConfig.Config {
			name := configEntry.Name
			nameBase := strings.TrimSuffix(name, path.Ext(name))
			namespaceName := configEntry.Namespace
			if namespaceName == "" {
				namespaceName = nameBase
			}

			// Track namespace for cleanup
			namespacesToCleanup[namespaceName] = true

			// Create a namespace if it does not exist
			if err := opts.client.Get(ctx, types.NamespacedName{Name: namespaceName}, &corev1.Namespace{}); err != nil {
				if k8sclient.IgnoreNotFound(err) != nil {
					require.NoError(t, err)
				}
				namespace := &corev1.Namespace{
					Name: namespaceName,
				}
				err := opts.client.Create(ctx, namespace)
				require.NoError(t, err)
			}

			gitRepo := sourcev1.GitRepository{}
			gitRepoNamespacedName := types.NamespacedName{Name: opts.testGitRepoName, Namespace: namespaceName}
			if stepNumber == 1 {
				// Create a GitRepository resource on the cluster
				gitRepo = makeGitRepository(gitRepoNamespacedName, opts.testGitRepoURL)
				err = opts.client.Create(ctx, &gitRepo)
				require.NoError(t, err)
				defer func() {
					// Clean up the GitRepository resource after the test
					err := opts.client.Delete(ctx, &gitRepo)
					if err != nil {
						if k8sclient.IgnoreNotFound(err) != nil {
							require.NoError(t, err)
						}
					}
				}()

				// Wait for the GitRepository to be created
				err = waitForGitRepositoryToExistWithGeneration(ctx, opts.client, gitRepoNamespacedName, &gitRepo, int64(stepNumber))
				require.NoError(t, err, "GitRepository was not created successfully")
			}

			// Fetch the latest GitRepository object
			err = opts.client.Get(ctx, gitRepoNamespacedName, &gitRepo)
			require.NoError(t, err)

			// Update the Status subresource
			updatedStatus := sourcev1.GitRepositoryStatus{
				ObservedGeneration: int64(stepNumber),
				Artifact: &meta.Artifact{
					URL:      opts.testGitRepoURL,
					Digest:   opts.testGitRepoSHA,
					Revision: fmt.Sprintf("v%d", stepNumber),
					LastUpdateTime: metav1.Time{
						Time: time.Now(),
					},
				},
				Conditions: []metav1.Condition{
					{
						Type:    "Ready",
						Status:  metav1.ConditionTrue,
						Reason:  "Succeeded",
						Message: "Repository is ready",
						LastTransitionTime: metav1.Time{
							Time: time.Now(),
						},
					},
				},
			}
			gitRepo.Status = updatedStatus
			err = opts.client.Status().Update(ctx, &gitRepo)
			require.NoError(t, err)

			// Now, the FluxController should reconcile the GitRepository and create the DeploymentTemplate resource.
			deploymentTemplateName := name
			deploymentTemplateNamespacedName := types.NamespacedName{Name: deploymentTemplateName, Namespace: namespaceName}
			deploymentTemplate := radappiov1alpha3.DeploymentTemplate{}
			err = waitForDeploymentTemplateToExistWithGeneration(ctx, opts.client, deploymentTemplateNamespacedName, &deploymentTemplate, int64(stepNumber))
			require.NoError(t, err)

			// Fetch the latest DeploymentTemplate object
			err = opts.client.Get(ctx, deploymentTemplateNamespacedName, &deploymentTemplate)
			require.NoError(t, err)
		}
	}
}

func makeGitRepository(namespacedName types.NamespacedName, url string) sourcev1.GitRepository {
	return sourcev1.GitRepository{
		Kind:       "GitRepository",
		APIVersion: "source.toolkit.fluxcd.io/v1",
		Name:       namespacedName.Name,
		Namespace:  namespacedName.Namespace,
		Spec: sourcev1.GitRepositorySpec{
			URL: url,
		},
	}
}

func waitForGitRepositoryToExistWithGeneration(ctx context.Context, k8sClient k8sclient.Client, key k8sclient.ObjectKey, obj k8sclient.Object, generation int64) error {
	timeout := 10 * time.Second
	interval := 200 * time.Millisecond
	deadlineCtx, deadlineCancel := context.WithTimeout(ctx, timeout)
	defer deadlineCancel()

	err := wait.PollUntilContextTimeout(deadlineCtx, interval, timeout, true, func(_ context.Context) (bool, error) {
		err := k8sClient.Get(ctx, key, obj)
		if err != nil {
			return false, nil // Continue polling
		}

		gitRepo, ok := obj.(*sourcev1.GitRepository)
		if !ok {
			return false, nil // Continue polling
		}

		if gitRepo.Generation != generation {
			return false, nil // Continue polling
		}

		return true, nil // Found
	})

	if err != nil {
		return fmt.Errorf("GitRepository %s/%s was not created successfully", key.Namespace, key.Name)
	}

	return nil
}

func waitForDeploymentTemplateToExistWithGeneration(ctx context.Context, k8sClient k8sclient.Client, key types.NamespacedName, obj k8sclient.Object, generation int64) error {
	timeout := 10 * time.Second
	interval := 200 * time.Millisecond
	deadlineCtx, deadlineCancel := context.WithTimeout(ctx, timeout)
	defer deadlineCancel()

	err := wait.PollUntilContextTimeout(deadlineCtx, interval, timeout, true, func(_ context.Context) (bool, error) {
		err := k8sClient.Get(ctx, key, obj)
		if err != nil {
			return false, nil // Continue polling
		}

		deploymentTemplate, ok := obj.(*radappiov1alpha3.DeploymentTemplate)
		if !ok {
			return false, nil // Continue polling
		}

		if deploymentTemplate.Generation != generation {
			return false, nil // Continue polling
		}

		return true, nil // Found
	})

	if err != nil {
		return fmt.Errorf("DeploymentTemplate %s/%s was not created successfully", key.Namespace, key.Name)
	}

	return nil
}

func Test_isSpecifiedInConfig(t *testing.T) {
	tests := []struct {
		name     string
		fileName string
		config   []ConfigEntry
		expected bool
	}{
		{
			name:     "File exists in config",
			fileName: "example.bicep",
			config: []ConfigEntry{
				{Name: "example.bicep"},
				{Name: "another.bicep"},
			},
			expected: true,
		},
		{
			name:     "File does not exist in config",
			fileName: "missing.bicep",
			config: []ConfigEntry{
				{Name: "example.bicep"},
				{Name: "another.bicep"},
			},
			expected: false,
		},
		{
			name:     "Empty config",
			fileName: "example.bicep",
			config:   []ConfigEntry{},
			expected: false,
		},
		{
			name:     "Nil config",
			fileName: "example.bicep",
			config:   nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isSpecifiedInConfig(tt.fileName, tt.config)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestFluxController_BicepProcessesDoNotOverlap(t *testing.T) {
	var running, peak atomic.Int32
	compiler := bicep.NewMockInterface(gomock.NewController(t))
	compiler.EXPECT().Call(gomock.Any()).DoAndReturn(func(args ...string) ([]byte, error) {
		n := running.Add(1)
		defer running.Add(-1)
		for current := peak.Load(); n > current && !peak.CompareAndSwap(current, n); current = peak.Load() {
		}
		time.Sleep(10 * time.Millisecond)
		return nil, errors.New("not compiled")
	}).Times(8)
	r := &FluxController{Bicep: compiler, FileSystem: filesystem.NewMemMapFileSystem()}

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { _, _ = r.runBicepBuild(t.Context(), "/repo", "app.bicep") })
		wg.Go(func() { _, _ = r.runBicepBuildParams(t.Context(), "/repo", "app.bicepparam") })
	}
	wg.Wait()
	require.Equal(t, int32(1), peak.Load())
}
