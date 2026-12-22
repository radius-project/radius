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

package redshift

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const domainType = "AWS::Redshift::CustomDomainAssociation"

// DomainAPI is the part of the Redshift client CustomDomainAssociation uses.
type DomainAPI interface {
	CreateCustomDomainAssociation(ctx context.Context, params *redshift.CreateCustomDomainAssociationInput, optFns ...func(*redshift.Options)) (*redshift.CreateCustomDomainAssociationOutput, error)
	ModifyCustomDomainAssociation(ctx context.Context, params *redshift.ModifyCustomDomainAssociationInput, optFns ...func(*redshift.Options)) (*redshift.ModifyCustomDomainAssociationOutput, error)
	DeleteCustomDomainAssociation(ctx context.Context, params *redshift.DeleteCustomDomainAssociationInput, optFns ...func(*redshift.Options)) (*redshift.DeleteCustomDomainAssociationOutput, error)
	DescribeClusters(ctx context.Context, params *redshift.DescribeClustersInput, optFns ...func(*redshift.Options)) (*redshift.DescribeClustersOutput, error)
}

var (
	_ native.Handler           = (*CustomDomainAssociation)(nil)
	_ native.IdentifierEncoder = (*CustomDomainAssociation)(nil)
	_ native.Validator         = (*CustomDomainAssociation)(nil)

	domainRegion = awsapi.InRegion[redshift.Options]

	// domainName is the form of a domain name AWS takes, in lowercase, so one domain has one identifier. AWS keeps
	// cluster identifiers in lowercase, so the handler takes them in the form registrationClusterName gives.
	domainName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9][a-z0-9-]{0,61}[a-z0-9]$`)

	// domainCertificate is the form of a certificate ARN, from the API reference.
	domainCertificate = regexp.MustCompile(`^arn:[\w+=/,.@-]+:acm:[\w+=/,.@-]*:[0-9]+:[\w+=,.@-]+(/[\w+=,.@-]+)*$`)
)

const (
	// domainMaxName and domainMaxCertificate are the longest domain name and certificate ARN AWS takes.
	domainMaxName        = 253
	domainMaxCertificate = 2048

	// domainNotFound is the code of an association AWS doesn't have, domainFault of a change AWS couldn't make to an
	// association, and domainBusy of a cluster that is busy with another change.
	domainNotFound = "CustomDomainAssociationNotFoundFault"
	domainFault    = "CustomCnameAssociationFault"
	domainBusy     = "InvalidClusterState"

	// domainReadyTimeout is how long UCP waits for a busy cluster before it sends a change, such as while a resize
	// runs.
	domainReadyTimeout = 30 * time.Minute

	// domainCreateVisibility is how long after CreateCustomDomainAssociation DescribeClusters may still not show the
	// cluster's new domain (native.Options.CreateVisibility). AWS doesn't document how soon Redshift shows it, so this
	// is a margin, not a measurement.
	domainCreateVisibility = 30 * time.Second
)

// domainOnce makes the SDK send a create or an update once. A change whose response is lost may have taken effect and
// left the cluster modifying, so a retry would get InvalidClusterState or CustomCnameAssociationFault, which reads as a
// change AWS rejected. A delete keeps the SDK's retries: UCP keeps the record of a delete AWS rejected, and the next
// delete finds the association gone.
func domainOnce(o *redshift.Options) {
	o.RetryMaxAttempts = 1
}

// CustomDomainAssociation serves AWS::Redshift::CustomDomainAssociation: the custom domain name of a provisioned
// cluster, made with CreateCustomDomainAssociation. Its identifier is ClusterIdentifier and CustomDomainName joined
// with "|", which the template gives. A cluster has at most one custom domain, and DescribeClusters returns it, so the
// handler reads the association with the cluster. A change of the association changes the cluster, so each operation
// waits for the cluster to be free before it sends its call, and before it finishes.
type CustomDomainAssociation struct {
	api DomainAPI
}

// NewCustomDomainAssociation returns the handler for Redshift custom domain associations.
func NewCustomDomainAssociation(api DomainAPI) *CustomDomainAssociation {
	return &CustomDomainAssociation{api: api}
}

// TypeName returns AWS::Redshift::CustomDomainAssociation.
func (h *CustomDomainAssociation) TypeName() string {
	return domainType
}

// Options returns how UCP uses the handler.
func (h *CustomDomainAssociation) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		ReadyTimeout:     domainReadyTimeout,
		CreateVisibility: domainCreateVisibility,
	}
}

// invalidDomain is the failure of a template value the handler can't send. It names the property and what it must be,
// never the value.
func invalidDomain(name string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an %s must be %s", name, domainType, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// domainCheck is a rule of a template value, so UCP rejects one AWS wouldn't take, such as "", before any AWS call.
type domainCheck struct {
	name  string
	want  string
	valid func(string) bool
}

// domainIdentifierChecks are the rules of the values that identify an association, and domainCertificateCheck the
// rule of its certificate.
var (
	domainIdentifierChecks = []domainCheck{
		{"ClusterIdentifier", "1 to 63 lowercase letters, digits, and hyphens, starting with a letter", registrationClusterName.MatchString},
		{"CustomDomainName", "a domain name in lowercase, of at most 253 characters", func(s string) bool {
			return len(s) <= domainMaxName && domainName.MatchString(s)
		}},
	}
	domainCertificateCheck = domainCheck{"CustomDomainCertificateArn", "the ARN of an ACM certificate", func(s string) bool {
		return len(s) <= domainMaxCertificate && domainCertificate.MatchString(s)
	}}
)

// checkDomain checks the values properties set against checks.
func checkDomain(properties map[string]any, checks ...domainCheck) error {
	for _, check := range checks {
		value, ok := properties[check.name]
		if !ok || value == nil {
			continue
		}
		s, ok := value.(string)
		switch {
		case ok && s == "":
			return awsapi.Empty(check.name, check.want)
		case !ok || !check.valid(s):
			return invalidDomain(check.name, check.want)
		}
	}
	return nil
}

// Identifier checks the values that identify the association, so UCP rejects one AWS wouldn't take before any AWS
// call, and returns ClusterIdentifier and CustomDomainName joined with "|", or "" when the template leaves either out.
func (h *CustomDomainAssociation) Identifier(properties map[string]any) (string, error) {
	if err := checkDomain(properties, domainIdentifierChecks...); err != nil {
		return "", err
	}
	cluster, domain := awsapi.String(properties, "ClusterIdentifier"), awsapi.String(properties, "CustomDomainName")
	if cluster == "" || domain == "" {
		return "", nil
	}
	return cluster + "|" + domain, nil
}

// Validate checks every value of a template before UCP saves anything for it.
func (h *CustomDomainAssociation) Validate(properties map[string]any) error {
	return checkDomain(properties, append(domainIdentifierChecks, domainCertificateCheck)...)
}

// splitDomain returns the cluster and domain of an identifier.
func (h *CustomDomainAssociation) splitDomain(identifier string) (string, string, error) {
	cluster, domain, _ := strings.Cut(identifier, "|")
	if checked, err := h.Identifier(map[string]any{"ClusterIdentifier": cluster, "CustomDomainName": domain}); err != nil || checked != identifier {
		return "", "", &native.Failure{
			Message:     fmt.Sprintf("the identifier %q of an %s must be ClusterIdentifier|CustomDomainName", identifier, domainType),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	return cluster, domain, nil
}

// cluster returns the cluster with the name, or ErrNotFound.
func (h *CustomDomainAssociation) cluster(ctx context.Context, region string, name string) (*types.Cluster, error) {
	out, err := h.api.DescribeClusters(ctx, &redshift.DescribeClustersInput{ClusterIdentifier: aws.String(name)}, domainRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, registrationClusterNotFound)
	}
	i := slices.IndexFunc(out.Clusters, func(c types.Cluster) bool { return aws.ToString(c.ClusterIdentifier) == name })
	if i < 0 {
		return nil, native.ErrNotFound
	}
	return &out.Clusters[i], nil
}

// domainProperties returns the properties of the custom domain of cluster, or nil when it has none.
func domainProperties(cluster *types.Cluster) map[string]any {
	domain := aws.ToString(cluster.CustomDomainName)
	if domain == "" {
		return nil
	}
	properties := map[string]any{"ClusterIdentifier": aws.ToString(cluster.ClusterIdentifier), "CustomDomainName": domain}
	if certificate := aws.ToString(cluster.CustomDomainCertificateArn); certificate != "" {
		properties["CustomDomainCertificateArn"] = certificate
	}
	if expiry := cluster.CustomDomainCertificateExpiryDate; expiry != nil {
		properties["CustomDomainCertificateExpiryTime"] = expiry.UTC().Format(time.RFC3339)
	}
	return properties
}

// clusterBusy returns why the cluster can't take a change yet, or "" when it can.
func clusterBusy(cluster *types.Cluster) string {
	if status := aws.ToString(cluster.ClusterStatus); slices.Contains(registrationClusterBusy, status) {
		return fmt.Sprintf("the Redshift cluster %q is %s", aws.ToString(cluster.ClusterIdentifier), status)
	}
	return ""
}

// Read returns the association's properties, or ErrNotFound when the cluster has another domain or none.
func (h *CustomDomainAssociation) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	region := native.Region(scope)
	name, domain, err := h.splitDomain(identifier)
	if err != nil {
		return nil, err
	}
	cluster, err := h.cluster(ctx, region, name)
	if err != nil {
		return nil, err
	}
	properties := domainProperties(cluster)
	if awsapi.String(properties, "CustomDomainName") != domain {
		return nil, native.ErrNotFound
	}
	return properties, nil
}

// readyCluster returns the cluster of a change, read before the change is sent: ErrNotFound when AWS has no such
// cluster, NotReady while it is busy, and the read's error as awsapi.RejectedRead sorts it, because a read changes
// nothing.
func (h *CustomDomainAssociation) readyCluster(ctx context.Context, region string, name string) (*types.Cluster, error) {
	cluster, err := h.cluster(ctx, region, name)
	if err != nil {
		return nil, awsapi.RejectedRead(err)
	}
	if reason := clusterBusy(cluster); reason != "" {
		return nil, &native.NotReady{Reason: reason}
	}
	return cluster, nil
}

// sent returns the error of a change sent with the SDK's retries or once, err, as UCP reports it. When AWS answered
// that the cluster is busy, or that it couldn't change the association while the cluster is busy, AWS changed nothing,
// so the change waits for the cluster (native.NotReady). A busy answer to a retry isn't: an earlier attempt whose
// answer was lost may have made the change that left the cluster busy, so its outcome is unknown. done reports, from
// a read of the cluster, whether AWS already has what the change makes, such as after an earlier attempt whose answer
// was lost.
func (h *CustomDomainAssociation) sent(ctx context.Context, region string, name string, err error, done func(*types.Cluster) bool) error {
	if !awsapi.HasCode(err, domainBusy, domainFault) || awsapi.Retried(err) {
		return awsapi.Rejected(awsapi.NotFound(err, domainNotFound, registrationClusterNotFound))
	}
	cluster, readErr := h.cluster(ctx, region, name)
	switch {
	case errors.Is(readErr, native.ErrNotFound):
		// AWS no longer has the cluster, so its answer stands.
		return awsapi.Rejected(err)
	case readErr != nil:
		return &native.Failure{
			Message:   fmt.Sprintf("AWS answered the change with %s, and reading the cluster to see why failed: %s. Deploy again.", err.Error(), readErr.Error()),
			Throttled: awsapi.Throttled(awsapi.RejectedRead(readErr)),
			Outcome:   native.OutcomeUnknown,
		}
	case done(cluster):
		return nil
	case clusterBusy(cluster) != "" || awsapi.HasCode(err, domainBusy):
		reason := clusterBusy(cluster)
		if reason == "" {
			reason = fmt.Sprintf("the Redshift cluster %q is busy with another change", name)
		}
		return &native.NotReady{Reason: reason}
	}
	return awsapi.Rejected(err)
}

// Create associates the domain with the cluster, once the cluster is free. A cluster with another domain is a client
// failure, because AWS keeps one domain for each cluster.
func (h *CustomDomainAssociation) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := h.Validate(request.Properties); err != nil {
		return "", err
	}
	// Validate checks the values Identifier reads.
	identifier, _ := h.Identifier(request.Properties)
	certificate := awsapi.String(request.Properties, "CustomDomainCertificateArn")
	if identifier == "" || certificate == "" {
		return "", invalidDomain("ClusterIdentifier, CustomDomainName, and CustomDomainCertificateArn", "set")
	}
	name, domain, _ := strings.Cut(identifier, "|")
	cluster, err := h.readyCluster(ctx, request.Region(), name)
	if errors.Is(err, native.ErrNotFound) {
		return "", invalidDomain("ClusterIdentifier", "a cluster AWS has")
	}
	if err != nil {
		return "", err
	}
	switch current := aws.ToString(cluster.CustomDomainName); current {
	case "":
	case domain:
		// UCP reads AWS by the identifier before it creates an association, so one AWS has now may be the one an
		// earlier attempt of this create made, such as one whose response was lost.
		return identifier, &native.Failure{
			Message:     fmt.Sprintf("AWS already associates %s with the cluster %s, which an earlier attempt of this deploy may have done. Deploy again to manage it.", domain, name),
			ClientError: true,
			Outcome:     native.OutcomeUnknown,
		}
	default:
		return "", &native.Failure{
			Message: fmt.Sprintf("The cluster %s already has the custom domain %s, and AWS keeps one domain for each cluster. "+
				"Delete that association first, or deploy it instead.", name, current),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	_, err = h.api.CreateCustomDomainAssociation(ctx, &redshift.CreateCustomDomainAssociationInput{
		ClusterIdentifier:          aws.String(name),
		CustomDomainName:           aws.String(domain),
		CustomDomainCertificateArn: aws.String(certificate),
	}, domainRegion(request.Region()), domainOnce)
	if err == nil {
		return identifier, nil
	}
	// AWS may have made the association when it didn't reject the call, such as when the response was lost, so
	// Create returns the identifier with the error.
	err = h.sent(ctx, request.Region(), name, err, func(c *types.Cluster) bool { return false })
	var failure *native.Failure
	switch {
	case errors.As(err, new(*native.NotReady)), ucp_aws.IsClientFault(err) && !errors.As(err, &failure):
		return "", err
	case errors.As(err, &failure) && failure.Outcome == native.OutcomeRejected:
		return "", err
	}
	return identifier, err
}

// Update changes the domain's certificate, once the cluster is free.
func (h *CustomDomainAssociation) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := h.Validate(request.Desired); err != nil {
		return err
	}
	if !slices.Contains(awsapi.Changed(request), "CustomDomainCertificateArn") {
		return nil
	}
	certificate := awsapi.String(request.Desired, "CustomDomainCertificateArn")
	if certificate == "" {
		return invalidDomain("CustomDomainCertificateArn", "set")
	}
	name, domain, err := h.splitDomain(request.Identifier)
	if err != nil {
		return err
	}
	cluster, err := h.readyCluster(ctx, request.Region(), name)
	if err != nil {
		return err
	}
	if aws.ToString(cluster.CustomDomainName) != domain {
		return native.ErrNotFound
	}
	_, err = h.api.ModifyCustomDomainAssociation(ctx, &redshift.ModifyCustomDomainAssociationInput{
		ClusterIdentifier:          aws.String(name),
		CustomDomainName:           aws.String(domain),
		CustomDomainCertificateArn: aws.String(certificate),
	}, domainRegion(request.Region()), domainOnce)
	if err == nil {
		return nil
	}
	return h.sent(ctx, request.Region(), name, err, func(c *types.Cluster) bool {
		return aws.ToString(c.CustomDomainName) == domain && aws.ToString(c.CustomDomainCertificateArn) == certificate
	})
}

// Delete removes the domain from the cluster, once the cluster is free.
func (h *CustomDomainAssociation) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	region := native.Region(scope)
	name, domain, err := h.splitDomain(identifier)
	if err != nil {
		return err
	}
	cluster, err := h.readyCluster(ctx, region, name)
	if err != nil {
		return err
	}
	if aws.ToString(cluster.CustomDomainName) != domain {
		return native.ErrNotFound
	}
	_, err = h.api.DeleteCustomDomainAssociation(ctx, &redshift.DeleteCustomDomainAssociationInput{
		ClusterIdentifier: aws.String(name),
		CustomDomainName:  aws.String(domain),
	}, domainRegion(region))
	if err == nil {
		return nil
	}
	return h.sent(ctx, region, name, err, func(c *types.Cluster) bool { return aws.ToString(c.CustomDomainName) != domain })
}

// List returns the custom domain of every cluster in the region that has one.
func (h *CustomDomainAssociation) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	region := native.Region(scope)
	out := []native.Resource{}
	pages := redshift.NewDescribeClustersPaginator(h.api, &redshift.DescribeClustersInput{})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx, domainRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.Clusters {
			if properties := domainProperties(&page.Clusters[i]); properties != nil {
				identifier := awsapi.String(properties, "ClusterIdentifier") + "|" + awsapi.String(properties, "CustomDomainName")
				out = append(out, native.Resource{Identifier: identifier, Properties: properties})
			}
		}
	}
	return out, nil
}

// Progress reads the cluster. A create or an update is done once the cluster has the domain and is free again, and a
// delete once the cluster no longer has the domain and is free, so the next change to the cluster isn't rejected. A
// create or an update whose domain the cluster no longer has, or a cluster AWS no longer has, is gone.
func (h *CustomDomainAssociation) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	region := native.Region(scope)
	name, domain, err := h.splitDomain(identifier)
	if err != nil {
		return native.Progress{}, err
	}
	cluster, err := h.cluster(ctx, region, name)
	if err != nil {
		return native.Progress{}, err
	}
	associated := aws.ToString(cluster.CustomDomainName) == domain
	status := aws.ToString(cluster.ClusterStatus)
	switch {
	case op == native.OperationDelete && associated:
		return native.Progress{State: "associated", Waiting: "deleted"}, nil
	case op != native.OperationDelete && !associated:
		return native.Progress{}, native.ErrNotFound
	case clusterBusy(cluster) != "":
		return native.Progress{State: "cluster " + status, Waiting: "cluster available"}, nil
	case op == native.OperationDelete:
		return native.Progress{}, native.ErrNotFound
	}
	return native.Progress{Done: true, State: status}, nil
}
