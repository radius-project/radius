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

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	armrpc_controller "github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/defaultoperation"
	"github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/armrpc/servicecontext"
	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/loadedtrust"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/authz/token"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/hosting"
	"github.com/radius-project/radius/pkg/middleware"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/credentialbroker"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/datamodel/converter"
	aws_frontend "github.com/radius-project/radius/pkg/ucp/frontend/aws"
	azure_frontend "github.com/radius-project/radius/pkg/ucp/frontend/azure"
	"github.com/radius-project/radius/pkg/ucp/frontend/modules"
	radius_frontend "github.com/radius-project/radius/pkg/ucp/frontend/radius"
	"github.com/radius-project/radius/pkg/ucp/frontend/versions"
	"github.com/radius-project/radius/pkg/ucp/internal/dataaccess"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/radius-project/radius/pkg/ucp/ucplog"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
)

// Service implements the hosting.Service interface for the UCP frontend API.
type Service struct {
	options                    *ucp.Options
	loadRequestHeaderConfigMap func(context.Context) (*corev1.ConfigMap, error)
	aggregationSource          *mtls.Source
	aggregationProof           *mtls.AggregationProof
	aggregationPodUID          string
	aggregationVerifier        *token.Verifier
	applicationHandler         http.Handler
	dataAccess                 http.Handler
	credentialBroker           http.Handler
	// componentStores routes component records to the owning component's store. Data access
	// and the credential broker share it so they read the same records.
	componentStores *dataaccess.Backends
	// kubernetesClients builds UCP's in-cluster clients for the broker's Kubernetes issuer.
	kubernetesClients func() (kubernetesClients, error)
	// loadedTrust and aggregationRecorder exist only when authorization is not off.
	loadedTrust         *loadedtrust.Store
	aggregationRecorder *loadedtrust.AggregationRecorder
	observerAddress     string
}

// DefaultModules returns a list of default modules that will be registered with the router.
func DefaultModules(options *ucp.Options) []modules.Initializer {
	return []modules.Initializer{
		aws_frontend.NewModule(options),
		azure_frontend.NewModule(options),
		radius_frontend.NewModule(options),
	}
}

var _ hosting.Service = (*Service)(nil)

// NewService creates a server to serve UCP API requests.
func NewService(options *ucp.Options) *Service {
	return &Service{
		options:                    options,
		loadRequestHeaderConfigMap: loadRequestHeaderConfigMap,
		kubernetesClients:          inClusterKubernetesClients,
		observerAddress:            net.JoinHostPort("127.0.0.1", strconv.Itoa(loadedtrust.ObserverPort)),
	}
}

// Name gets this service name.
func (s *Service) Name() string {
	return "api"
}

// Initialize sets up the router, database provider, secret provider, status manager, AWS config, AWS clients,
// registers the routes, configures the default planes, and sets up the http server with the appropriate middleware. It
// returns an http server and an error if one occurs.
func (s *Service) Initialize(ctx context.Context) (*http.Server, error) {
	config := s.options.Config
	if config.CallerAuthentication != nil && config.KubernetesCallerAuthentication != nil {
		return nil, fmt.Errorf("callerAuthentication and kubernetesCallerAuthentication are mutually exclusive")
	}
	if (config.CallerAuthentication != nil || config.KubernetesCallerAuthentication != nil) && config.Server.TLSCertificateDirectory == "" {
		return nil, fmt.Errorf("caller authentication requires a TLS server certificate directory")
	}
	authenticator, err := authorization.NewRequestHeaderAuthenticator(config.CallerAuthentication)
	if err != nil {
		return nil, err
	}
	if config.KubernetesCallerAuthentication != nil {
		configMap, err := s.loadRequestHeaderConfigMap(ctx)
		if err != nil {
			return nil, fmt.Errorf("load Kubernetes request-header trust: %w", err)
		}
		authenticator, err = authorization.NewKubernetesRequestHeaderAuthenticator(configMap, *config.KubernetesCallerAuthentication)
		if err != nil {
			return nil, fmt.Errorf("configure Kubernetes request-header trust: %w", err)
		}
	}
	if config.Authorization.EffectiveMode() != authz.ModeOff {
		if config.Server.TLSCertificateDirectory == "" {
			return nil, errors.New("aggregated caller authentication requires a TLS server certificate directory")
		}
		if s.aggregationVerifier == nil {
			s.aggregationVerifier, err = mtls.NewTokenVerifier(config.Authorization, mtls.Receiver{Name: "ucp"})
			if err != nil {
				return nil, fmt.Errorf("initialize aggregated caller authentication: %w", err)
			}
		}
	}
	r := chi.NewRouter()

	// Allow tests to override the default modules.
	modules := s.options.Modules
	if modules == nil {
		// If unset, use the default modules.
		modules = DefaultModules(s.options)
	}

	err = Register(ctx, r, modules, s.options)
	if err != nil {
		return nil, err
	}

	err = s.configureDefaultPlanes(ctx)
	if err != nil {
		return nil, err
	}

	app := http.Handler(r)
	app = servicecontext.ARMRequestCtx(s.options.Config.Server.PathBase, s.options.Config.Environment.RoleLocation)(app)
	// Internal components may call only the routes in their standing permissions.
	var previewed authorization.PreviewedRequest
	if s.options.Execution != nil {
		previewed = s.options.Execution.CoversPreview
	}
	app = authorization.ComponentAllowList(s.options.Config.Authorization.EffectiveMode(), s.options.Config.Server.PathBase, previewed)(app)
	app = middleware.WithLogger(app)
	app = authorization.Inspection(s.options.UserAuthorization, s.options.Config.Server.PathBase)(app)
	app = authorization.ObserveRequests(s.options.UserAuthorization, s.options.Config.Server.PathBase)(app)
	if s.options.Config.Authorization.EffectiveMode() != authz.ModeOff {
		s.loadedTrust = loadedtrust.NewStore(nil)
		s.aggregationRecorder = loadedtrust.NewAggregationRecorder(nil)
		// Only requests the Kubernetes authenticating proxy delivered can leave aggregation evidence.
		app = s.aggregationRecorder.Middleware(func(r *http.Request) bool {
			_, ok := authorization.IdentityFromContext(r.Context())
			return ok
		})(app)
	}
	app = authenticator.Middleware(app)
	app = execution.StripInboundHeaders(app)
	s.applicationHandler = app
	if config.Authorization.EffectiveMode() != authz.ModeOff {
		component := mtls.TokenMiddleware(s.aggregationVerifier, config.Authorization.EffectiveMode(), nil)(app)
		proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// A proxy certificate authorizes this transport, not a component
			// identity or reuse of a caller-supplied bearer token downstream.
			r = r.WithContext(authz.WithoutIdentity(r.Context()))
			r.Header = r.Header.Clone()
			r.Header.Del("Authorization")
			s.applicationHandler.ServeHTTP(w, r)
		})
		app = authenticator.ProxyMiddleware(config.Authorization.EffectiveMode(), proxy, component)
	}

	server := &http.Server{
		Addr:                         s.options.Config.Server.Address(),
		TLSConfig:                    authenticator.TLSConfig(),
		ReadHeaderTimeout:            10 * time.Second,
		DisableGeneralOptionsHandler: config.Authorization.EffectiveMode() != authz.ModeOff,
		// Need to be able to respond to requests with planes and resourcegroups segments with any casing e.g.: /Planes, /resourceGroups
		// AWS SDK is case sensitive. Therefore, cannot use lowercase middleware. Therefore, introducing a new middleware that translates
		// the path for only these segments and preserves the case for the other parts of the path.
		// TODO: https://github.com/radius-project/radius/issues/5921
		Handler: commonHTTPMiddleware(app),
		BaseContext: func(ln net.Listener) context.Context {
			return ctx
		},
	}
	return server, nil
}

func commonHTTPMiddleware(next http.Handler) http.Handler {
	next = otelhttp.NewHandler(
		middleware.NormalizePath(next),
		"ucp",
		otelhttp.WithMeterProvider(otel.GetMeterProvider()),
		otelhttp.WithTracerProvider(otel.GetTracerProvider()))

	// TODO: Remove the high-cardinality workaround when opentelemetry-go fixes
	// https://github.com/open-telemetry/opentelemetry-go-contrib/issues/3765.
	return middleware.RemoveRemoteAddr(next)
}

// configureDefaultPlanes saves the planes in the configuration. It runs on every start, so the planes usually exist
// already, and other copies of UCP can be starting at the same time.
func (s *Service) configureDefaultPlanes(ctx context.Context) error {
	for _, plane := range s.options.Config.Initialization.Planes {
		err := s.createPlane(ctx, plane)
		if err != nil {
			return fmt.Errorf("failed to configure default plane %s: %w", plane.ID, err)
		}
	}

	return nil
}

// maxPlaneAttempts bounds the retries of createPlane. Each retry follows a save by another copy of UCP that is starting
// or by an API request, so the bound is only reached under sustained contention.
const maxPlaneAttempts = 16

// createPlane saves plane unless the stored plane already has its settings. If the stored plane changes before it is
// saved, createPlane reads it again and starts over.
func (s *Service) createPlane(ctx context.Context, plane ucp.Plane) error {
	body, err := json.Marshal(plane)
	if err != nil {
		return err
	}

	resourceID, err := resources.ParseScope(plane.ID)
	if err != nil {
		return err
	}

	if len(resourceID.ScopeSegments()) != 1 {
		return fmt.Errorf("invalid plane ID: %s", plane.ID)
	}

	db, err := s.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return err
	}

	opts := armrpc_controller.Options{
		DatabaseClient: db,
	}

	var ctrl armrpc_controller.Controller
	switch strings.ToLower(resourceID.ScopeSegments()[0].Type) {
	case "aws":
		ctrl, err = defaultoperation.NewDefaultSyncPut(opts,
			armrpc_controller.ResourceOptions[datamodel.AWSPlane]{
				RequestConverter:  converter.AWSPlaneDataModelFromVersioned,
				ResponseConverter: converter.AWSPlaneDataModelToVersioned,
				UpdateFilters:     []armrpc_controller.UpdateFilter[datamodel.AWSPlane]{skipUnchangedPlane},
			})

	case "azure":
		ctrl, err = defaultoperation.NewDefaultSyncPut(opts,
			armrpc_controller.ResourceOptions[datamodel.AzurePlane]{
				RequestConverter:  converter.AzurePlaneDataModelFromVersioned,
				ResponseConverter: converter.AzurePlaneDataModelToVersioned,
				UpdateFilters:     []armrpc_controller.UpdateFilter[datamodel.AzurePlane]{skipUnchangedPlane},
			})

	case "radius":
		ctrl, err = defaultoperation.NewDefaultSyncPut(opts,
			armrpc_controller.ResourceOptions[datamodel.RadiusPlane]{
				RequestConverter:  converter.RadiusPlaneDataModelFromVersioned,
				ResponseConverter: converter.RadiusPlaneDataModelToVersioned,
				UpdateFilters:     []armrpc_controller.UpdateFilter[datamodel.RadiusPlane]{skipUnchangedPlane},
			})

	default:
		err = fmt.Errorf("invalid plane type: %s", resourceID.ScopeSegments()[0].Type)
	}
	if err != nil {
		return err
	}

	for range maxPlaneAttempts {
		err = s.putPlane(ctx, ctrl, plane.ID, body)
		if !errors.Is(err, &database.ErrConcurrency{}) {
			return err
		}
	}

	return fmt.Errorf("the plane kept changing while it was being saved: %w", err)
}

// putPlane sends a PUT request for the plane to ctrl.
func (s *Service) putPlane(ctx context.Context, ctrl armrpc_controller.Controller, planeID string, body []byte) error {
	// Using the latest API version to make a request to configure the default planes
	url := fmt.Sprintf("%s?api-version=%s", planeID, versions.DefaultAPIVersion)
	request, err := http.NewRequest(http.MethodPut, url, bytes.NewBuffer(body))
	if err != nil {
		return err
	}
	request.Header.Add("Content-Type", "application/json")

	// Wrap the request in an ARM RPC context because this call will bypass the middleware
	// that normally does this for us.
	rpcContext, err := v1.FromARMRequest(request, s.options.Config.Server.PathBase, s.options.Config.Environment.RoleLocation)
	if err != nil {
		return err
	}
	wrappedCtx := v1.WithARMRequestContext(ctx, rpcContext)

	_, err = ctrl.Run(wrappedCtx, nil, request)
	if err != nil {
		return err
	}

	return nil
}

// skipUnchangedPlane is an update filter that ends the request without a save if the stored plane already has the
// settings in the configuration. Copies of UCP that start together then don't change the plane under each other.
//
// If copies have different settings, as in an upgrade, the last one to save the plane wins. Nothing records which
// settings are newer.
func skipUnchangedPlane[P interface {
	*T
	v1.ResourceDataModel
}, T any](_ context.Context, newPlane *T, oldPlane *T, _ *armrpc_controller.Options) (rest.Response, error) {
	if oldPlane == nil {
		return nil, nil
	}

	// Compare the stored plane to what a save would store. A save clears CreatedAPIVersion, which is not a setting.
	saved := *newPlane
	base := P(&saved).GetBaseResource()
	base.CreatedAPIVersion = P(oldPlane).GetBaseResource().CreatedAPIVersion
	base.SetProvisioningState(v1.ProvisioningStateSucceeded)
	if !equality.Semantic.DeepEqual(&saved, oldPlane) {
		return nil, nil
	}

	return rest.NewNoContentResponse(), nil
}

// listenAndServe serves the API that the Kubernetes API server aggregates. When the authorization mode is not off,
// cert-manager issues and rotates its certificate, so it is reloaded from the directory without a restart.
func (s *Service) listenAndServe(ctx context.Context, service *http.Server) error {
	dir := s.options.Config.Server.TLSCertificateDirectory
	switch {
	case dir == "":
		return service.ListenAndServe()
	case s.options.Config.Authorization.EffectiveMode() == authz.ModeOff:
		return service.ListenAndServeTLS(dir+"/"+mtls.CertFile, dir+"/"+mtls.KeyFile)
	}

	// Only the serving key pair rotates here. The authenticator owns client trust.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	config, source, err := mtls.NewServingConfig(ctx, dir, service.TLSConfig)
	if err != nil {
		return fmt.Errorf("failed to initialize aggregation serving certificate: %w", err)
	}
	service.TLSConfig = config
	source.GuardServingGeneration(service)
	if err := s.configureAggregationIdentity(service); err != nil {
		return err
	}
	if err := s.startLoadedTrustObserver(ctx, source); err != nil {
		return err
	}
	return service.ListenAndServeTLS("", "")
}

// Run sets up a server to listen on a given address, and shuts it down when the context is done. It returns an
// error if the server fails to start or stops unexpectedly.
func (s *Service) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	logger := ucplog.FromContextOrDiscard(ctx)
	service, err := s.Initialize(ctx)
	if err != nil {
		return err
	}
	if err := s.initializeDataAccess(ctx); err != nil {
		return fmt.Errorf("initialize internal data access: %w", err)
	}
	if err := s.initializeCredentialBroker(ctx); err != nil {
		return fmt.Errorf("initialize credential broker: %w", err)
	}
	if s.aggregationVerifier != nil {
		if err := s.aggregationVerifier.Refresh(ctx); err != nil {
			logger.Error(err, "Failed to load aggregated caller token signing keys; retrying in the background")
		}
		go s.aggregationVerifier.Run(ctx)
	}
	// Capture shared routes before adding aggregation-only identity headers or
	// TLS policy. Internal component traffic must not attest the API-server route.
	internal := s.internalServer(service)

	internalErr := make(chan error, 1)
	if s.options.Config.Authorization.EffectiveMode() != authz.ModeOff {
		if s.options.Config.Server.InternalPort == 0 {
			return errors.New("server.internalPort is required when the authorization mode is not off")
		}
		go func() {
			<-ctx.Done()
			_ = internal.Shutdown(ctx)
		}()
		go func() {
			logger.Info(fmt.Sprintf("listening for internal traffic on: '%s'...", internal.Addr))
			err := mtls.ListenAndServe(ctx, internal, s.options.Config.Authorization, mtls.Receiver{Name: "ucp"})
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				internalErr <- fmt.Errorf("internal endpoint failed: %w", err)
				_ = service.Shutdown(ctx)
			}
		}()
	}

	go func() {
		<-ctx.Done()
		_ = service.Shutdown(ctx)
	}()
	logger.Info(fmt.Sprintf("listening on: '%s'...", s.options.Config.Server.Address()))
	err = s.listenAndServe(ctx, service)

	select {
	case ierr := <-internalErr:
		return ierr
	default:
	}

	if err == http.ErrServerClosed {
		// We expect this, safe to ignore.
		logger.Info("Server stopped...")
		return nil
	} else if err != nil {
		return err
	}

	logger.Info("Server stopped...")
	return nil
}

// startLoadedTrustObserver serves UCP's loaded-trust observations on a loopback-only
// listener with the aggregation serving certificate. Only a port-forward reaches it.
func (s *Service) startLoadedTrustObserver(ctx context.Context, source *mtls.Source) error {
	if s.loadedTrust == nil {
		return nil
	}
	self, err := loadedtrust.NewProducer(loadedtrust.ProducerOptions{Component: loadedtrust.ComponentUCP,
		Authorization: s.options.Config.Authorization, PodUID: os.Getenv(mtls.PodUIDEnv)})
	if err != nil {
		return fmt.Errorf("failed to initialize loaded-trust observation: %w", err)
	}
	observer, err := loadedtrust.NewObserver(s.loadedTrust, self, s.aggregationRecorder)
	if err != nil {
		return fmt.Errorf("failed to initialize loaded-trust observation: %w", err)
	}
	s.aggregationRecorder.SetServingSource(source)
	go func() {
		// Observation is never on the business path, so a failure only leaves it unavailable.
		if err := loadedtrust.ServeObserver(ctx, s.observerAddress, source, observer); err != nil {
			ucplog.FromContextOrDiscard(ctx).Error(err, "Loaded-trust observer stopped")
		}
	}()
	return nil
}

func withAggregationPodUID(next http.Handler, podUID string) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set(mtls.AggregationPodUIDHeader, podUID)
		writer.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(writer, request)
	})
}

// internalServer returns a server for internal component traffic. It serves the same
// routes as the aggregation endpoint on InternalPort, so the Kubernetes API aggregation
// endpoint and its certificate are unchanged.
func (s *Service) internalServer(aggregation *http.Server) *http.Server {
	// Even a certificate trusted by both CAs cannot assert user identity here.
	// Component token authentication remains the responsibility of mtls.Serve.
	componentBoundary := &authorization.RequestHeaderAuthenticator{}
	sharedHandler := s.applicationHandler
	if sharedHandler == nil {
		sharedHandler = aggregation.Handler
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.options.Config.Authorization.EffectiveMode() == authz.ModeEnforce && dataaccess.IsPath(r.URL.Path) {
			if s.dataAccess == nil {
				http.Error(w, "Data access is not initialized", http.StatusServiceUnavailable)
				return
			}
			s.dataAccess.ServeHTTP(w, r)
			return
		}
		if s.options.Config.Authorization.EffectiveMode() != authz.ModeOff && credentialbroker.IsPath(r.URL.Path) {
			// Only enforce claims operations. Components keep standing credentials in dryRun,
			// so the broker refuses there even for a lease left by an earlier enforce epoch.
			if s.options.Config.Authorization.EffectiveMode() != authz.ModeEnforce {
				w.Header().Set("Cache-Control", "no-store")
				response := execution.ErrorResponse(r.Context(), execution.ErrEnforcementRequired, r.Method, r.URL.Path)
				_ = response.Apply(r.Context(), w, r)
				return
			}
			if s.credentialBroker == nil {
				http.Error(w, "Credential broker is not enabled", http.StatusServiceUnavailable)
				return
			}
			s.credentialBroker.ServeHTTP(w, r)
			return
		}
		sharedHandler.ServeHTTP(w, r)
	})
	if s.loadedTrust != nil {
		// Loaded-trust reports are accepted only here, never on the aggregation listener.
		reports := loadedtrust.NewReceiver(s.loadedTrust, s.options.Config.Authorization)
		shared := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == mtls.LoadedTrustReportPath {
				reports.ServeHTTP(w, r)
				return
			}
			shared.ServeHTTP(w, r)
		})
	}
	return &http.Server{
		Addr:              fmt.Sprintf("%s:%d", s.options.Config.Server.Host, s.options.Config.Server.InternalPort),
		Handler:           commonHTTPMiddleware(componentBoundary.Middleware(mtls.WithInternalIdentityHandler(handler, s.options.Config.Authorization, "ucp"))),
		BaseContext:       aggregation.BaseContext,
		ReadHeaderTimeout: 10 * time.Second,
	}
}
