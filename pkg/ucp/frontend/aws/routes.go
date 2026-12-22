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

package aws

import (
	"context"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudcontrol"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/kafka"
	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"github.com/radius-project/radius/pkg/armrpc/frontend/controller"
	"github.com/radius-project/radius/pkg/armrpc/frontend/defaultoperation"
	"github.com/radius-project/radius/pkg/armrpc/frontend/server"
	aztoken "github.com/radius-project/radius/pkg/azure/tokencredentials"
	"github.com/radius-project/radius/pkg/retry"
	"github.com/radius-project/radius/pkg/ucp"
	"github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	nativehandlers "github.com/radius-project/radius/pkg/ucp/aws/native/handlers"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
	sdk_cred "github.com/radius-project/radius/pkg/ucp/credentials"
	"github.com/radius-project/radius/pkg/ucp/datamodel"
	"github.com/radius-project/radius/pkg/ucp/datamodel/converter"
	awsproxy_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/awsproxy"
	aws_credential_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/credentials/aws"
	planes_ctrl "github.com/radius-project/radius/pkg/ucp/frontend/controller/planes"
	"github.com/radius-project/radius/pkg/ucp/internal/execution"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
	"github.com/radius-project/radius/pkg/validator"
)

const (
	planeCollectionPath = "/planes/aws"
	planeResourcePath   = "/planes/aws/{planeName}"

	resourceCollectionPath = planeResourcePath + "/accounts/{accountId}/regions/{region}/providers/{providerNamespace}/{resourceType}"
	operationResultsPath   = planeResourcePath + "/accounts/{accountId}/regions/{region}/providers/{providerNamespace}/locations/{location}/operationResults/{operationId}"
	operationStatusesPath  = planeResourcePath + "/accounts/{accountId}/regions/{region}/providers/{providerNamespace}/locations/{location}/operationStatuses/{operationId}"

	credentialResourcePath   = planeResourcePath + "/providers/System.AWS/credentials/{credentialName}"
	credentialCollectionPath = planeResourcePath + "/providers/System.AWS/credentials"

	// OperationTypeAWSResource is the operation type for CRUDL operations on AWS resources.
	OperationTypeAWSResource = records.OperationType
)

// InitializeClients creates the AWS clients in options that are not set yet. The server calls it before the frontend
// and backend start, so both use the same clients. Tests set the clients first to use mocks.
func InitializeClients(ctx context.Context, options *ucp.Options) error {
	if options.AWSClients.CloudControl != nil && options.AWSClients.CloudFormation != nil && options.AWSClients.Kafka != nil {
		return nil
	}

	awsConfig, err := newAWSConfig(ctx, options)
	if err != nil {
		return err
	}
	if options.AWSClients.CloudControl == nil {
		// The client keeps each attempt of a failed call, so UCP can tell a call the SDK only retried after throttles,
		// which AWS rejected, from one whose outcome is unknown (see awsapi.Retried).
		options.AWSClients.CloudControl = cloudcontrol.NewFromConfig(awsConfig, func(o *cloudcontrol.Options) {
			o.APIOptions = append(o.APIOptions, awsapi.RecordAttempts)
		})
	}
	if options.AWSClients.CloudFormation == nil {
		options.AWSClients.CloudFormation = ucp_aws.NewDescribeTypeCache(cloudformation.NewFromConfig(awsConfig), ucp_aws.DefaultDescribeTypeCacheTTL)
	}
	if options.AWSClients.Kafka == nil {
		options.AWSClients.Kafka = kafka.NewFromConfig(awsConfig)
	}
	if options.AWSClients.Native == nil {
		options.AWSClients.Native, err = nativehandlers.NewRegistry(awsConfig)
		if err != nil {
			return err
		}
	}
	return nil
}

// Initialize initializes the AWS module.
func (m *Module) Initialize(ctx context.Context) (http.Handler, error) {
	secretClient, err := m.options.SecretProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}

	// The server creates the clients before it starts. Create them here only when the module runs without the server.
	if err := InitializeClients(ctx, m.options); err != nil {
		return nil, err
	}
	awsClients := m.options.AWSClients

	m.loadFingerprintKey(ctx)

	baseRouter := server.NewSubrouter(m.router, m.options.Config.Server.PathBase+"/")

	// AWS resource requests that name an execution record are bound to it (see execution.BindAWSPlaneRequest), and
	// operation status and result requests drop the record header. A nil runtime, when component authorization is
	// off, leaves requests unbound.
	executionRuntime := ucp.ExecutionRuntimeOrFallback(m.options)

	apiValidator := validator.APIValidator(validator.Options{
		SpecLoader:         m.options.SpecLoader,
		ResourceTypeGetter: validator.UCPResourceTypeGetter,
	})

	planeResourceOptions := controller.ResourceOptions[datamodel.AWSPlane]{
		RequestConverter:  converter.AWSPlaneDataModelFromVersioned,
		ResponseConverter: converter.AWSPlaneDataModelToVersioned,
	}

	// URLs for lifecycle of planes
	planeCollectionRouter := server.NewSubrouter(baseRouter, planeCollectionPath, apiValidator)
	planeResourceRouter := server.NewSubrouter(baseRouter, planeResourcePath, apiValidator)

	handlerOptions := []server.HandlerOptions{
		{
			// This is a scope query so we can't use the default operation.
			ParentRouter:  planeCollectionRouter,
			Method:        v1.OperationList,
			ResourceType:  datamodel.AWSPlaneResourceType,
			OperationType: &v1.OperationType{Type: datamodel.AWSPlaneResourceType, Method: v1.OperationList},
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return &planes_ctrl.ListPlanesByType[*datamodel.AWSPlane, datamodel.AWSPlane]{
					Operation: controller.NewOperation(opts, planeResourceOptions),
				}, nil
			},
		},
		{
			ParentRouter:  planeResourceRouter,
			Method:        v1.OperationGet,
			ResourceType:  datamodel.AWSPlaneResourceType,
			OperationType: &v1.OperationType{Type: datamodel.AWSPlaneResourceType, Method: v1.OperationGet},
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return defaultoperation.NewGetResource(opts, planeResourceOptions)
			},
		},
		{
			ParentRouter:  planeResourceRouter,
			Method:        v1.OperationPut,
			ResourceType:  datamodel.AWSPlaneResourceType,
			OperationType: &v1.OperationType{Type: datamodel.AWSPlaneResourceType, Method: v1.OperationPut},
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return defaultoperation.NewDefaultSyncPut(opts, planeResourceOptions)
			},
		},
		{
			ParentRouter:  planeResourceRouter,
			Method:        v1.OperationDelete,
			ResourceType:  datamodel.AWSPlaneResourceType,
			OperationType: &v1.OperationType{Type: datamodel.AWSPlaneResourceType, Method: v1.OperationDelete},
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return defaultoperation.NewDefaultSyncDelete(opts, planeResourceOptions)
			},
		},
		{
			// URLs for standard UCP resource async status result.
			ParentRouter:  server.NewSubrouter(baseRouter, operationResultsPath, execution.AWSPlaneStatusMiddleware),
			Method:        v1.OperationGet,
			OperationType: &v1.OperationType{Type: OperationResultsResourceType, Method: v1.OperationGet},
			ResourceType:  OperationResultsResourceType,
			ControllerFactory: func(opt controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewGetAWSOperationResults(opt)
			},
		},
		{
			// URLs for standard UCP resource async status.
			ParentRouter:  server.NewSubrouter(baseRouter, operationStatusesPath, execution.AWSPlaneStatusMiddleware),
			Method:        v1.OperationGet,
			OperationType: &v1.OperationType{Type: OperationStatusResourceType, Method: v1.OperationGet},
			ResourceType:  OperationStatusResourceType,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewGetAWSOperationStatuses(opts)
			},
		},
	}

	resourceCollectionRouter := server.NewSubrouter(baseRouter, resourceCollectionPath, execution.AWSPlaneMiddleware(executionRuntime, m.options.Config.Server.PathBase))
	handlerOptions = append(handlerOptions, []server.HandlerOptions{
		{
			// URLs for standard UCP resource lifecycle operations.
			ParentRouter:  resourceCollectionRouter,
			Method:        v1.OperationList,
			OperationType: &v1.OperationType{Type: OperationTypeAWSResource, Method: v1.OperationList},
			ResourceType:  OperationTypeAWSResource,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewListAWSResources(opts, awsClients)
			},
		},
		{
			ParentRouter:  resourceCollectionRouter,
			Path:          "/{resourceName}",
			Method:        v1.OperationPut,
			OperationType: &v1.OperationType{Type: OperationTypeAWSResource, Method: v1.OperationPut},
			ResourceType:  OperationTypeAWSResource,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewCreateOrUpdateAWSResource(opts, awsClients, m.FingerprintKey)
			},
		},
		{
			ParentRouter:  resourceCollectionRouter,
			Path:          "/{resourceName}",
			Method:        v1.OperationDelete,
			OperationType: &v1.OperationType{Type: OperationTypeAWSResource, Method: v1.OperationDelete},
			ResourceType:  OperationTypeAWSResource,
			ControllerFactory: func(opts controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewDeleteAWSResource(opts, awsClients)
			},
		},
		{
			ParentRouter:  resourceCollectionRouter,
			Path:          "/{resourceName}",
			Method:        v1.OperationGet,
			OperationType: &v1.OperationType{Type: OperationTypeAWSResource, Method: v1.OperationGet},
			ResourceType:  OperationTypeAWSResource,
			ControllerFactory: func(opt controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewGetAWSResource(opt, awsClients)
			},
		},
	}...)

	// POST /:get reads an AWS resource by its identifier properties, for an `existing` block that sets them. It reads
	// AWS directly and never saves a record. Creates, updates, and deletes go by alias on the routes above.
	handlerOptions = append(handlerOptions, []server.HandlerOptions{
		{
			ParentRouter:  resourceCollectionRouter,
			Path:          "/:get",
			Method:        v1.OperationGetImperative,
			OperationType: &v1.OperationType{Type: OperationTypeAWSResource, Method: v1.OperationGetImperative},
			ResourceType:  OperationTypeAWSResource,
			ControllerFactory: func(opt controller.Options) (controller.Controller, error) {
				return awsproxy_ctrl.NewGetAWSResourceWithPost(opt, awsClients, retry.NewDefaultRetryer())
			},
		},
	}...)

	// URLs for operations on AWS credential resources.
	//
	// These use the OpenAPI spec validator. General AWS operations DO NOT use the spec validator
	// because we rely on CloudControl's validation.
	credentialCollectionRouter := server.NewSubrouter(baseRouter, credentialCollectionPath, apiValidator)
	credentialResourceRouter := server.NewSubrouter(baseRouter, credentialResourcePath, apiValidator)

	handlerOptions = append(handlerOptions, []server.HandlerOptions{
		{
			ParentRouter: credentialCollectionRouter,
			ResourceType: v20231001preview.AWSCredentialType,
			Method:       v1.OperationList,
			ControllerFactory: func(opt controller.Options) (controller.Controller, error) {
				return defaultoperation.NewListResources(opt,
					controller.ResourceOptions[datamodel.AWSCredential]{
						RequestConverter:  converter.AWSCredentialDataModelFromVersioned,
						ResponseConverter: converter.AWSCredentialDataModelToVersioned,
					},
				)
			},
		},
		{
			ParentRouter: credentialResourceRouter,
			ResourceType: v20231001preview.AWSCredentialType,
			Method:       v1.OperationGet,
			ControllerFactory: func(opt controller.Options) (controller.Controller, error) {
				return defaultoperation.NewGetResource(opt,
					controller.ResourceOptions[datamodel.AWSCredential]{
						RequestConverter:  converter.AWSCredentialDataModelFromVersioned,
						ResponseConverter: converter.AWSCredentialDataModelToVersioned,
					},
				)
			},
		},
		{
			ParentRouter: credentialResourceRouter,
			Method:       v1.OperationPut,
			ResourceType: v20231001preview.AWSCredentialType,
			ControllerFactory: func(o controller.Options) (controller.Controller, error) {
				return aws_credential_ctrl.NewCreateOrUpdateAWSCredential(o, secretClient)
			},
		},
		{
			ParentRouter: credentialResourceRouter,
			Method:       v1.OperationDelete,
			ResourceType: v20231001preview.AWSCredentialType,
			ControllerFactory: func(o controller.Options) (controller.Controller, error) {
				return aws_credential_ctrl.NewDeleteAWSCredential(o, secretClient)
			},
		},
	}...)

	databaseClient, err := m.options.DatabaseProvider.GetClient(ctx)
	if err != nil {
		return nil, err
	}

	ctrlOpts := controller.Options{
		Address:        m.options.Config.Server.Address(),
		DatabaseClient: databaseClient,
		PathBase:       m.options.Config.Server.PathBase,
		StatusManager:  m.options.StatusManager,

		KubeClient:   nil, // Unused by AWS module
		ResourceType: "",  // Set dynamically
	}

	for _, h := range handlerOptions {
		if err := server.RegisterHandler(ctx, h, ctrlOpts); err != nil {
			return nil, err
		}
	}

	return m.router, nil
}

// loadFingerprintKey loads the HMAC key for fingerprints of write-only values. A missing or invalid key does not stop
// UCP from starting: the error is logged and kept for the requests that need the key.
func (m *Module) loadFingerprintKey(ctx context.Context) {
	path := m.options.Config.AWS.FingerprintKeyFile
	if path == "" {
		path = ucp_aws.DefaultFingerprintKeyFile
	}

	m.fingerprintKey, m.fingerprintKeyErr = ucp_aws.LoadFingerprintKey(path)
	logger := ucplog.FromContextOrDiscard(ctx)
	if m.fingerprintKeyErr != nil {
		logger.Error(m.fingerprintKeyErr, "The AWS fingerprint key is not available; AWS resource PUTs that need a fingerprint of a write-only value will fail", "secret", ucp_aws.FingerprintKeySecretName)
		return
	}

	logger.Info("Loaded the AWS fingerprint key", "keyID", m.fingerprintKey.ID())
}

func newAWSConfig(ctx context.Context, options *ucp.Options) (aws.Config, error) {
	logger := ucplog.FromContextOrDiscard(ctx)
	credProviders := []func(*config.LoadOptions) error{}

	switch options.Config.Identity.AuthMethod {
	case ucp.AuthUCPCredential:
		provider, err := sdk_cred.NewAWSCredentialProvider(options.SecretProvider, options.UCP, &aztoken.AnonymousCredential{})
		if err != nil {
			return aws.Config{}, err
		}
		p := ucp_aws.NewUCPCredentialProvider(provider, ucp_aws.DefaultExpireDuration)
		credProviders = append(credProviders, config.WithCredentialsProvider(p))
		logger.Info("Configuring 'UCPCredential' authentication mode using UCP Credential API")

	default:
		logger.Info("Configuring default authentication mode with environment variable.")
	}

	awscfg, err := config.LoadDefaultConfig(ctx, credProviders...)
	if err != nil {
		return aws.Config{}, err
	}
	if err := ucp.ConfigureAWSPlane(&awscfg, options.Config, options.AWSPlaneIssuer); err != nil {
		return aws.Config{}, err
	}

	return awscfg, nil
}
