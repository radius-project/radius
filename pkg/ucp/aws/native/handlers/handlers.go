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

// Package handlers lists the native AWS handlers UCP registers.
package handlers

import (
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	acmpcasdk "github.com/aws/aws-sdk-go-v2/service/acmpca"
	amplifysdk "github.com/aws/aws-sdk-go-v2/service/amplify"
	appsyncsdk "github.com/aws/aws-sdk-go-v2/service/appsync"
	chimesdkvoicesdk "github.com/aws/aws-sdk-go-v2/service/chimesdkvoice"
	cloudwatchsdk "github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	codebuildsdk "github.com/aws/aws-sdk-go-v2/service/codebuild"
	codecommitsdk "github.com/aws/aws-sdk-go-v2/service/codecommit"
	connectsdk "github.com/aws/aws-sdk-go-v2/service/connect"
	dmssdk "github.com/aws/aws-sdk-go-v2/service/databasemigrationservice"
	datazonesdk "github.com/aws/aws-sdk-go-v2/service/datazone"
	daxsdk "github.com/aws/aws-sdk-go-v2/service/dax"
	docdbsdk "github.com/aws/aws-sdk-go-v2/service/docdb"
	ec2sdk "github.com/aws/aws-sdk-go-v2/service/ec2"
	elbv2sdk "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	emrsdk "github.com/aws/aws-sdk-go-v2/service/emr"
	fsxsdk "github.com/aws/aws-sdk-go-v2/service/fsx"
	globalacceleratorsdk "github.com/aws/aws-sdk-go-v2/service/globalaccelerator"
	gluesdk "github.com/aws/aws-sdk-go-v2/service/glue"
	grafanasdk "github.com/aws/aws-sdk-go-v2/service/grafana"
	iamsdk "github.com/aws/aws-sdk-go-v2/service/iam"
	iotsdk "github.com/aws/aws-sdk-go-v2/service/iot"
	kinesisanalyticsv2sdk "github.com/aws/aws-sdk-go-v2/service/kinesisanalyticsv2"
	kmssdk "github.com/aws/aws-sdk-go-v2/service/kms"
	lakeformationsdk "github.com/aws/aws-sdk-go-v2/service/lakeformation"
	lambdamicrovmssdk "github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	licensemanagersdk "github.com/aws/aws-sdk-go-v2/service/licensemanager"
	medialivesdk "github.com/aws/aws-sdk-go-v2/service/medialive"
	neptunesdk "github.com/aws/aws-sdk-go-v2/service/neptune"
	networkfirewallsdk "github.com/aws/aws-sdk-go-v2/service/networkfirewall"
	networkmanagersdk "github.com/aws/aws-sdk-go-v2/service/networkmanager"
	opensearchsdk "github.com/aws/aws-sdk-go-v2/service/opensearch"
	quicksightsdk "github.com/aws/aws-sdk-go-v2/service/quicksight"
	rdssdk "github.com/aws/aws-sdk-go-v2/service/rds"
	redshiftsdk "github.com/aws/aws-sdk-go-v2/service/redshift"
	redshiftserverlesssdk "github.com/aws/aws-sdk-go-v2/service/redshiftserverless"
	route53sdk "github.com/aws/aws-sdk-go-v2/service/route53"
	s3sdk "github.com/aws/aws-sdk-go-v2/service/s3"
	s3controlsdk "github.com/aws/aws-sdk-go-v2/service/s3control"
	s3tablessdk "github.com/aws/aws-sdk-go-v2/service/s3tables"
	sagemakersdk "github.com/aws/aws-sdk-go-v2/service/sagemaker"
	servicecatalogsdk "github.com/aws/aws-sdk-go-v2/service/servicecatalog"
	sessdk "github.com/aws/aws-sdk-go-v2/service/ses"
	sesv2sdk "github.com/aws/aws-sdk-go-v2/service/sesv2"
	snssdk "github.com/aws/aws-sdk-go-v2/service/sns"
	stssdk "github.com/aws/aws-sdk-go-v2/service/sts"
	transfersdk "github.com/aws/aws-sdk-go-v2/service/transfer"

	"github.com/radius-project/radius/pkg/aws/schemas"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/acmpca"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/amplify"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/appsync"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/chime"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/chimevoice"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/cloudwatch"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/codebuild"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/codecommit"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/connect"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/datazone"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/dax"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/dms"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/docdb"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/ec2"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/elbv2"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/emr"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/fsx"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/globalaccelerator"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/glue"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/grafana"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/iam"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/iot"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/kinesisanalyticsv2"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/kms"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/lakeformation"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/lambda"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/licensemanager"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/medialive"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/neptune"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/networkfirewall"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/networkmanager"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/opensearch"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/quicksight"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/rds"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/redshift"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/redshiftserverless"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/route53"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/s3"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/s3tables"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/sagemaker"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/servicecatalog"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/ses"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/sns"
	"github.com/radius-project/radius/pkg/ucp/aws/native/handlers/transfer"
)

// All returns the native handlers UCP serves, each using cfg for its AWS clients. Add a handler here when its schema
// is in pkg/aws/schemas. The clients keep the SDK's attempts of a failed call on its error (awsapi.RecordAttempts), so a
// handler can tell a call AWS rejected from a retry an earlier attempt of which may have reached AWS.
func All(cfg aws.Config) []native.Handler {
	cfg.APIOptions = append(slices.Clone(cfg.APIOptions), awsapi.RecordAttempts)
	chimeAPI := chimesdkvoicesdk.NewFromConfig(cfg)
	cloudwatchAPI := cloudwatchsdk.NewFromConfig(cfg)
	codebuildAPI := codebuildsdk.NewFromConfig(cfg)
	codecommitAPI := codecommitsdk.NewFromConfig(cfg)
	datazoneAPI := datazonesdk.NewFromConfig(cfg)
	docdbAPI := docdbsdk.NewFromConfig(cfg)
	ec2API := ec2sdk.NewFromConfig(cfg)
	globalacceleratorAPI := globalacceleratorsdk.NewFromConfig(cfg)
	lakeformationAPI := lakeformationsdk.NewFromConfig(cfg)
	rdsAPI := rdssdk.NewFromConfig(cfg)
	s3API := s3sdk.NewFromConfig(cfg)
	s3controlAPI := s3controlsdk.NewFromConfig(cfg)
	sesv2API := sesv2sdk.NewFromConfig(cfg)
	stsAPI := stssdk.NewFromConfig(cfg)
	opensearchAPI := opensearchsdk.NewFromConfig(cfg)
	quicksightAPI := quicksightsdk.NewFromConfig(cfg)
	redshiftAPI := redshiftsdk.NewFromConfig(cfg)
	redshiftServerlessAPI := redshiftserverlesssdk.NewFromConfig(cfg)
	sagemakerAPI := sagemakersdk.NewFromConfig(cfg)
	return []native.Handler{
		docdb.NewCluster(docdbAPI),
		docdb.NewInstance(docdbAPI),
		dax.NewCluster(daxsdk.NewFromConfig(cfg)),
		dms.NewReplicationInstance(dmssdk.NewFromConfig(cfg)),
		emr.NewCluster(emrsdk.NewFromConfig(cfg)),
		fsx.NewFileSystem(fsxsdk.NewFromConfig(cfg)),
		ec2.NewClientVpnEndpoint(ec2API),
		ec2.NewClientVpnTargetNetworkAssociation(ec2API),
		ec2.NewNetworkAclEntry(ec2API),
		ec2.NewNetworkInterfacePermission(ec2API),
		ec2.NewVPNGatewayRoutePropagation(ec2API),
		ec2.NewInstanceState(ec2API),
		ec2.NewMainRouteTableAssociation(ec2API),
		ec2.NewSecondarySubnet(ec2API),
		ec2.NewTransitGatewayPrefixListReference(ec2API),
		elbv2.NewListenerCertificate(elbv2sdk.NewFromConfig(cfg)),
		lakeformation.NewDataLakeSettings(lakeformationAPI),
		lakeformation.NewPermissions(lakeformationAPI, stsAPI),
		lakeformation.NewResource(lakeformationAPI),
		lakeformation.NewTagExpression(lakeformationAPI, stsAPI),
		codebuild.NewProject(codebuildAPI),
		codebuild.NewResourcePolicy(codebuildAPI),
		codecommit.NewApprovalRuleTemplate(codecommitAPI),
		codecommit.NewApprovalRuleTemplateAssociation(codecommitAPI),
		medialive.NewChannel(medialivesdk.NewFromConfig(cfg)),
		appsync.NewGraphQLSchema(appsyncsdk.NewFromConfig(cfg), s3API),
		cloudwatch.NewAnomalyDetector(cloudwatchAPI, stsAPI),
		cloudwatch.NewManagedInsightRule(cloudwatchAPI, stsAPI),
		sagemaker.NewTrialComponent(sagemakerAPI),
		sagemaker.NewHubContentReference(sagemakerAPI),
		kinesisanalyticsv2.NewLoggingOption(kinesisanalyticsv2sdk.NewFromConfig(cfg)),
		chimevoice.NewTerminationCredentials(chimeAPI),
		servicecatalog.NewAcceptedPortfolioShare(servicecatalogsdk.NewFromConfig(cfg)),
		servicecatalog.NewBudgetAssociation(servicecatalogsdk.NewFromConfig(cfg)),
		globalaccelerator.NewCustomRoutingAccelerator(globalacceleratorAPI),
		globalaccelerator.NewCustomRoutingListener(globalacceleratorAPI),
		globalaccelerator.NewCustomRoutingEndpointGroup(globalacceleratorAPI),
		licensemanager.NewLicenseConfigurationAssociation(licensemanagersdk.NewFromConfig(cfg), ec2API),
		iam.NewUserToGroupAddition(iamsdk.NewFromConfig(cfg)),
		amplify.NewBackendEnvironment(amplifysdk.NewFromConfig(cfg)),
		lambda.NewMicrovm(lambdamicrovmssdk.NewFromConfig(cfg)),
		neptune.NewClusterEndpoint(neptunesdk.NewFromConfig(cfg)),
		networkmanager.NewTransitGatewayConnectPeerAssociation(networkmanagersdk.NewFromConfig(cfg), ec2API),
		glue.NewPartitionIndex(gluesdk.NewFromConfig(cfg)),
		rds.NewActivityStream(rdsAPI),
		quicksight.NewFolderMembership(quicksightAPI),
		quicksight.NewTemplateAlias(quicksightAPI),
		rds.NewDBInstanceState(rdsAPI),
		rds.NewTenantDatabase(rdsAPI),
		redshiftserverless.NewUsageLimit(redshiftServerlessAPI),
		redshiftserverless.NewEndpointAccess(redshiftServerlessAPI),
		redshiftserverless.NewCustomDomainAssociation(redshiftServerlessAPI),
		redshiftserverless.NewScheduledAction(redshiftServerlessAPI),
		s3.NewBucketRequestPayment(s3API),
		s3.NewMultiRegionAccessPointRoutes(s3controlAPI),
		s3.NewAccessGrantsInstanceResourcePolicy(s3controlAPI),
		s3tables.NewTableReplication(s3tablessdk.NewFromConfig(cfg)),
		iot.NewThingGroupMembership(iotsdk.NewFromConfig(cfg)),
		transfer.NewAccess(transfersdk.NewFromConfig(cfg)),
		chime.NewLoggingConfiguration(chimeAPI),
		chime.NewStreamingConfiguration(chimeAPI),
		chime.NewOrigination(chimeAPI),
		chime.NewTermination(chimeAPI),
		kms.NewGrant(kmssdk.NewFromConfig(cfg)),
		acmpca.NewPolicy(acmpcasdk.NewFromConfig(cfg)),
		networkfirewall.NewResourcePolicy(networkfirewallsdk.NewFromConfig(cfg)),
		route53.NewVPCAssociationAuthorization(route53sdk.NewFromConfig(cfg)),
		ses.NewEmailIdentityPolicy(sesv2API),
		ses.NewIdentityNotificationTopic(sessdk.NewFromConfig(cfg)),
		ses.NewDedicatedIPAssignment(sesv2API),
		opensearch.NewVpcEndpoint(opensearchAPI, ec2API),
		opensearch.NewVpcEndpointAccess(opensearchAPI),
		opensearch.NewOutboundConnection(opensearchAPI, stsAPI),
		opensearch.NewPackage(opensearchAPI, stsAPI),
		opensearch.NewPackageAssociation(opensearchAPI),
		grafana.NewWorkspaceServiceAccount(grafanasdk.NewFromConfig(cfg)),
		redshift.NewDataShareAuthorization(redshiftAPI),
		redshift.NewDataShareConsumerAssociation(redshiftAPI),
		redshift.NewNamespaceRegistration(redshiftAPI, redshiftServerlessAPI),
		redshift.NewPartnerIntegration(redshiftAPI),
		redshift.NewAuthenticationProfile(redshiftAPI),
		redshift.NewCustomDomainAssociation(redshiftAPI),
		redshift.NewSnapshotAuthorization(redshiftAPI),
		redshift.NewRedshiftIdcApplication(redshiftAPI),
		sns.NewPlatformApplication(snssdk.NewFromConfig(cfg)),
		connect.NewPhoneNumberContactFlowAssociation(connectsdk.NewFromConfig(cfg)),
		datazone.NewGlossary(datazoneAPI),
		datazone.NewGlossaryTerm(datazoneAPI),
		datazone.NewAssetType(datazoneAPI),
	}
}

// NewRegistry returns the registry of every handler All returns, with the schemas built into Radius.
func NewRegistry(cfg aws.Config) (*native.Registry, error) {
	catalog, err := schemas.Load()
	if err != nil {
		return nil, err
	}
	return native.NewRegistry(catalog, All(cfg)...)
}
