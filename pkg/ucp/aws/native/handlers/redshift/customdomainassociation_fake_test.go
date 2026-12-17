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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"
	"github.com/aws/aws-sdk-go-v2/service/redshift/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// domainCluster is a cluster of the fake, and domainClusterType keeps the fake's clusters in the store, apart from
	// the associations the handler serves.
	domainCluster     = "analytics"
	domainClusterType = "AWS::Redshift::Cluster"

	// domainValidation is the code of a value outside the limits of the API reference.
	domainValidation = "ValidationError"

	// domainBusyReads is how many reads of a cluster show it modifying after a change of its custom domain.
	domainBusyReads = 2

	// domainExpiry is when the fake's certificates expire.
	domainExpiry = "2027-11-20T00:00:00Z"
)

var (
	// domainCertificates are certificates ACM issued for the fake's domains.
	domainCertificates = []string{
		"arn:aws:acm:us-west-2:123456789012:certificate/11111111-1111-1111-1111-111111111111",
		"arn:aws:acm:us-west-2:123456789012:certificate/22222222-2222-2222-2222-222222222222",
	}

	// domainLabel is one label of a domain name in the API reference's pattern, which takes any case.
	domainLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
)

// domainAPIFault returns the client fault AWS returns with the code.
func domainAPIFault(code string, message string) error {
	return &smithy.GenericAPIError{Code: code, Message: message, Fault: smithy.FaultClient}
}

// addDomainClusters adds the fake's clusters to store.
func addDomainClusters(store *awsfake.CloudControl) {
	for _, name := range []string{domainCluster, "reports"} {
		store.Put(domainClusterType, name, map[string]any{"ClusterIdentifier": name})
	}
}

// domainFake is an in-memory Redshift API for custom domain associations of provisioned clusters. It keeps them in an
// awsfake store, in the type's property format, so the suite's Cloud Control sees the same resources, and the
// clusters under domainClusterType. It follows the rules in domainAPI, and where AWS's docs are silent it takes the
// side that is harder for the handler: each change leaves the cluster modifying for domainBusyReads reads, and a
// change while the cluster is busy fails with busyCode.
type domainFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// busy counts the reads for which each cluster still shows modifying, and held keeps a cluster modifying until it
	// is released.
	busy map[string]int
	held map[string]bool

	// busyCode is the code of a change to a busy cluster.
	busyCode string

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ DomainAPI = (*domainFake)(nil)

func newDomainFake(store *awsfake.CloudControl) *domainFake {
	return &domainFake{store: store, busy: map[string]int{}, held: map[string]bool{}, busyCode: domainBusy, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *domainFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// hold keeps the cluster modifying until the returned function releases it.
func (f *domainFake) hold(cluster string) func() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[cluster] = true
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.held, cluster)
	}
}

// validDomainName reports whether name is a domain name in the API reference's pattern and length.
func validDomainName(name string) bool {
	labels := strings.Split(name, ".")
	if len(name) < 1 || len(name) > domainMaxName || len(labels) < 2 || len(labels[len(labels)-1]) < 2 {
		return false
	}
	for _, label := range labels {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

// check checks the values of a change against the API reference's limits, and that the account has the cluster and
// it is free. certificate is nil for a delete.
func (f *domainFake) check(cluster *string, domain *string, certificate *string, delete bool) error {
	if cluster == nil || domain == nil || (!delete && certificate == nil) {
		return domainAPIFault(domainValidation, "ClusterIdentifier, CustomDomainName, and CustomDomainCertificateArn are required")
	}
	if !validDomainName(*domain) {
		return domainAPIFault(domainValidation, "Value at 'customDomainName' failed to satisfy constraint")
	}
	if !delete && (len(*certificate) < 20 || len(*certificate) > domainMaxCertificate || !domainCertificate.MatchString(*certificate)) {
		return domainAPIFault(domainValidation, "Value at 'customDomainCertificateArn' failed to satisfy constraint")
	}
	if f.store.Resource(domainClusterType, strings.ToLower(*cluster)) == nil {
		return domainAPIFault(registrationClusterNotFound, "Cluster "+*cluster+" not found.")
	}
	if f.held[strings.ToLower(*cluster)] || f.busy[strings.ToLower(*cluster)] > 0 {
		return domainAPIFault(f.busyCode, "There is an operation running on the Cluster. Please try to modify it later.")
	}
	return nil
}

// association returns the identifier and properties of the custom domain of the cluster, or "" and nil when it has
// none.
func (f *domainFake) association(cluster string) (string, map[string]any) {
	for _, id := range f.store.List(domainType) {
		if strings.HasPrefix(id, cluster+"|") {
			return id, f.store.Resource(domainType, id)
		}
	}
	return "", nil
}

// changed leaves the cluster modifying for domainBusyReads reads after a change.
func (f *domainFake) changed(cluster string) {
	f.busy[cluster] = domainBusyReads
}

func (f *domainFake) CreateCustomDomainAssociation(ctx context.Context, in *redshift.CreateCustomDomainAssociationInput, _ ...func(*redshift.Options)) (*redshift.CreateCustomDomainAssociationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateCustomDomainAssociation"); err != nil {
		return nil, err
	}
	if err := f.check(in.ClusterIdentifier, in.CustomDomainName, in.CustomDomainCertificateArn, false); err != nil {
		return nil, err
	}
	cluster, domain := strings.ToLower(*in.ClusterIdentifier), strings.ToLower(*in.CustomDomainName)
	if id, _ := f.association(cluster); id != "" {
		return nil, domainAPIFault(domainFault, "The cluster already has a custom domain name.")
	}
	f.store.Put(domainType, cluster+"|"+domain, map[string]any{
		"ClusterIdentifier":                 cluster,
		"CustomDomainName":                  domain,
		"CustomDomainCertificateArn":        *in.CustomDomainCertificateArn,
		"CustomDomainCertificateExpiryTime": domainExpiry,
	})
	f.changed(cluster)
	return &redshift.CreateCustomDomainAssociationOutput{
		ClusterIdentifier:          aws.String(cluster),
		CustomDomainName:           aws.String(domain),
		CustomDomainCertificateArn: in.CustomDomainCertificateArn,
		CustomDomainCertExpiryTime: aws.String(domainExpiry),
	}, nil
}

func (f *domainFake) ModifyCustomDomainAssociation(ctx context.Context, in *redshift.ModifyCustomDomainAssociationInput, _ ...func(*redshift.Options)) (*redshift.ModifyCustomDomainAssociationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ModifyCustomDomainAssociation"); err != nil {
		return nil, err
	}
	if err := f.check(in.ClusterIdentifier, in.CustomDomainName, in.CustomDomainCertificateArn, false); err != nil {
		return nil, err
	}
	cluster, domain := strings.ToLower(*in.ClusterIdentifier), strings.ToLower(*in.CustomDomainName)
	id, properties := f.association(cluster)
	if id != cluster+"|"+domain {
		return nil, domainAPIFault(domainNotFound, "The custom domain name couldn't be found.")
	}
	properties["CustomDomainCertificateArn"] = *in.CustomDomainCertificateArn
	f.store.Put(domainType, id, properties)
	f.changed(cluster)
	return &redshift.ModifyCustomDomainAssociationOutput{
		ClusterIdentifier:          aws.String(cluster),
		CustomDomainName:           aws.String(domain),
		CustomDomainCertificateArn: in.CustomDomainCertificateArn,
		CustomDomainCertExpiryTime: aws.String(domainExpiry),
	}, nil
}

func (f *domainFake) DeleteCustomDomainAssociation(ctx context.Context, in *redshift.DeleteCustomDomainAssociationInput, _ ...func(*redshift.Options)) (*redshift.DeleteCustomDomainAssociationOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteCustomDomainAssociation"); err != nil {
		return nil, err
	}
	if err := f.check(in.ClusterIdentifier, in.CustomDomainName, nil, true); err != nil {
		return nil, err
	}
	cluster, domain := strings.ToLower(*in.ClusterIdentifier), strings.ToLower(*in.CustomDomainName)
	if id, _ := f.association(cluster); id != cluster+"|"+domain {
		return nil, domainAPIFault(domainNotFound, "The custom domain name couldn't be found.")
	}
	f.store.Remove(domainType, cluster+"|"+domain)
	f.changed(cluster)
	return &redshift.DeleteCustomDomainAssociationOutput{}, nil
}

// clusterOf returns the cluster with the name as DescribeClusters does, with its custom domain, and counts the read.
func (f *domainFake) clusterOf(name string) types.Cluster {
	status := "available"
	if f.held[name] || f.busy[name] > 0 {
		status = "modifying"
	}
	if f.busy[name] > 0 {
		f.busy[name]--
	}
	cluster := types.Cluster{ClusterIdentifier: aws.String(name), ClusterStatus: aws.String(status)}
	if _, properties := f.association(name); properties != nil {
		cluster.CustomDomainName = aws.String(awsapi.String(properties, "CustomDomainName"))
		cluster.CustomDomainCertificateArn = aws.String(awsapi.String(properties, "CustomDomainCertificateArn"))
		if expiry, err := time.Parse(time.RFC3339, awsapi.String(properties, "CustomDomainCertificateExpiryTime")); err == nil {
			cluster.CustomDomainCertificateExpiryDate = aws.Time(expiry)
		}
	}
	return cluster
}

func (f *domainFake) DescribeClusters(ctx context.Context, in *redshift.DescribeClustersInput, _ ...func(*redshift.Options)) (*redshift.DescribeClustersOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeClusters"); err != nil {
		return nil, err
	}
	if in.ClusterIdentifier != nil {
		name := strings.ToLower(*in.ClusterIdentifier)
		if f.store.Resource(domainClusterType, name) == nil {
			return nil, domainAPIFault(registrationClusterNotFound, "Cluster "+*in.ClusterIdentifier+" not found.")
		}
		return &redshift.DescribeClustersOutput{Clusters: []types.Cluster{f.clusterOf(name)}}, nil
	}
	limit := 100
	if in.MaxRecords != nil {
		if *in.MaxRecords < 20 || *in.MaxRecords > 100 {
			return nil, domainAPIFault("InvalidParameterValue", "MaxRecords must be between 20 and 100")
		}
		limit = int(*in.MaxRecords)
	}
	start := 0
	if in.Marker != nil {
		var err error
		if start, err = strconv.Atoi(*in.Marker); err != nil {
			return nil, domainAPIFault("InvalidParameterValue", "invalid marker")
		}
	}
	names := f.store.List(domainClusterType)
	slices.Sort(names)
	out := &redshift.DescribeClustersOutput{}
	for i := start; i < len(names) && i < start+limit; i++ {
		out.Clusters = append(out.Clusters, f.clusterOf(names[i]))
	}
	if start+limit < len(names) {
		out.Marker = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}
