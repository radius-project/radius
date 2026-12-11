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
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/redshift"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/nativetest"
)

const (
	domainReference = "https://docs.aws.amazon.com/redshift/latest/APIReference/"

	// domainChangeUnclear is what the pages of the calls that change an association leave unclear.
	domainChangeUnclear = "The page gives each value's length and pattern without the error code of a value outside " +
		"them; the fake answers ValidationError, as Redshift does for other calls. The page doesn't say whether the " +
		"cluster must be available, or what a change does to the cluster's status. The fake takes the side that is " +
		"harder for the handler: it rejects a change while the cluster is busy with InvalidClusterState, Redshift's " +
		"code for a busy cluster, and leaves the cluster modifying for two reads after each change. The page names " +
		"UnsupportedOperation without saying when AWS returns it, so the fake never does."
)

// domainCall is a call against a fake Redshift API for custom domain associations, after any calls it needs to set
// up.
type domainCall func(ctx context.Context, f *domainFake) error

// domainAgainst returns calls as a rule's Break or Check, made in order against one fake backed by store, which has
// the fake's clusters. It stops at the first call that fails, and returns its error.
func domainAgainst(calls ...domainCall) func(ctx context.Context, store *awsfake.CloudControl) error {
	return func(ctx context.Context, store *awsfake.CloudControl) error {
		addDomainClusters(store)
		f := newDomainFake(store)
		for _, call := range calls {
			if err := call(ctx, f); err != nil {
				return err
			}
		}
		return nil
	}
}

// domainInput is the values of a change: the fake's cluster, db.example.com, and its first certificate, with the
// changes edits make.
type domainInput struct {
	cluster, domain, certificate *string
}

func newDomainInput(edits ...func(*domainInput)) domainInput {
	in := domainInput{cluster: aws.String(domainCluster), domain: aws.String("db.example.com"), certificate: aws.String(domainCertificates[0])}
	for _, edit := range edits {
		edit(&in)
	}
	return in
}

func createDomain(edits ...func(*domainInput)) domainCall {
	return func(ctx context.Context, f *domainFake) error {
		in := newDomainInput(edits...)
		_, err := f.CreateCustomDomainAssociation(ctx, &redshift.CreateCustomDomainAssociationInput{ClusterIdentifier: in.cluster, CustomDomainName: in.domain, CustomDomainCertificateArn: in.certificate})
		return err
	}
}

func modifyDomain(edits ...func(*domainInput)) domainCall {
	return func(ctx context.Context, f *domainFake) error {
		in := newDomainInput(edits...)
		_, err := f.ModifyCustomDomainAssociation(ctx, &redshift.ModifyCustomDomainAssociationInput{ClusterIdentifier: in.cluster, CustomDomainName: in.domain, CustomDomainCertificateArn: in.certificate})
		return err
	}
}

func deleteDomain(edits ...func(*domainInput)) domainCall {
	return func(ctx context.Context, f *domainFake) error {
		in := newDomainInput(edits...)
		_, err := f.DeleteCustomDomainAssociation(ctx, &redshift.DeleteCustomDomainAssociationInput{ClusterIdentifier: in.cluster, CustomDomainName: in.domain})
		return err
	}
}

// describeDomainCluster returns a call that reads the cluster, and fails unless it has the status and domain.
func describeDomainCluster(name string, status string, domain string) domainCall {
	return func(ctx context.Context, f *domainFake) error {
		out, err := f.DescribeClusters(ctx, &redshift.DescribeClustersInput{ClusterIdentifier: aws.String(name)})
		if err != nil {
			return err
		}
		c := out.Clusters[0]
		if got := aws.ToString(c.ClusterStatus); got != status {
			return fmt.Errorf("the cluster is %s, not %s", got, status)
		}
		if got := aws.ToString(c.CustomDomainName); got != domain {
			return fmt.Errorf("the cluster has the domain %q, not %q", got, domain)
		}
		return nil
	}
}

// waitDomainCluster reads the cluster until it is free.
func waitDomainCluster(ctx context.Context, f *domainFake) error {
	for range domainBusyReads {
		if _, err := f.DescribeClusters(ctx, &redshift.DescribeClustersInput{ClusterIdentifier: aws.String(domainCluster)}); err != nil {
			return err
		}
	}
	return nil
}

func domainOnCluster(name string) func(*domainInput) {
	return func(in *domainInput) { in.cluster = aws.String(name) }
}

func domainNamed(name string) func(*domainInput) {
	return func(in *domainInput) { in.domain = aws.String(name) }
}

func domainCertificateArn(arn *string) func(*domainInput) {
	return func(in *domainInput) { in.certificate = arn }
}

// domainChangeRules are the rules of a call that changes an association.
func domainChangeRules(call func(edits ...func(*domainInput)) domainCall, setup ...domainCall) []nativetest.Rule {
	then := func(c domainCall) func(ctx context.Context, store *awsfake.CloudControl) error {
		return domainAgainst(append(append([]domainCall{}, setup...), c)...)
	}
	return []nativetest.Rule{
		{
			Rule:  "the cluster exists",
			Break: then(call(domainOnCluster("missing"))),
			Code:  registrationClusterNotFound,
		},
		{
			Rule:  "the domain name is labels of letters, digits, and hyphens, of at most 253 characters",
			Break: then(call(domainNamed("-db.example.com"))),
			Code:  domainValidation,
		},
		{
			Rule:  "a domain name has a top-level label of at least two characters",
			Break: then(call(domainNamed("db.example.c"))),
			Code:  domainValidation,
		},
		{
			Rule:  "a domain name is at most 253 characters",
			Break: then(call(domainNamed(strings.Repeat("a.", 126) + "com"))),
			Code:  domainValidation,
		},
		{
			Rule:  "AWS doesn't change an association while the cluster is busy with another change",
			Break: then(func(ctx context.Context, f *domainFake) error { defer f.hold(domainCluster)(); return call()(ctx, f) }),
			Code:  domainBusy,
		},
	}
}

// domainCertificateRules are the rules of the certificate of a create or a modify.
func domainCertificateRules(call func(edits ...func(*domainInput)) domainCall, setup ...domainCall) []nativetest.Rule {
	then := func(c domainCall) func(ctx context.Context, store *awsfake.CloudControl) error {
		return domainAgainst(append(append([]domainCall{}, setup...), c)...)
	}
	return []nativetest.Rule{
		{
			Rule:  "the certificate ARN is required",
			Break: then(call(domainCertificateArn(nil))),
			Code:  domainValidation,
		},
		{
			Rule:  "the certificate ARN is an ACM ARN",
			Break: then(call(domainCertificateArn(aws.String("arn:aws:iam::123456789012:server-certificate/db")))),
			Code:  domainValidation,
		},
	}
}

// domainAPI records the Redshift calls CustomDomainAssociation makes.
var domainAPI = map[string]nativetest.Call{
	"CreateCustomDomainAssociation": {
		Doc: domainReference + "API_CreateCustomDomainAssociation.html",
		Rules: append(append(domainChangeRules(createDomain), domainCertificateRules(createDomain)...), []nativetest.Rule{
			{
				Rule:  "a cluster has at most one custom domain",
				Break: domainAgainst(createDomain(), waitDomainCluster, createDomain(domainNamed("other.example.com"))),
				Code:  domainFault,
				Doc:   domainReference + "API_Cluster.html",
			},
			{
				Rule:  "AWS reports the domain, its certificate, and when the certificate expires on the cluster",
				Check: domainAgainst(createDomain(), waitDomainCluster, describeDomainCluster(domainCluster, "available", "db.example.com")),
				Doc:   domainReference + "API_Cluster.html",
			},
		}...),
		Unclear: domainChangeUnclear + " The page doesn't say what AWS answers for a domain the cluster already has, so " +
			"the fake answers CustomCnameAssociationFault. The page doesn't say whether AWS checks that ACM issued the " +
			"certificate for the domain; the fake doesn't.",
	},
	"ModifyCustomDomainAssociation": {
		Doc: domainReference + "API_ModifyCustomDomainAssociation.html",
		Rules: append(append(domainChangeRules(modifyDomain, createDomain(), waitDomainCluster), domainCertificateRules(modifyDomain, createDomain(), waitDomainCluster)...), []nativetest.Rule{
			{
				Rule:  "the association exists",
				Break: domainAgainst(modifyDomain()),
				Code:  domainNotFound,
			},
		}...),
		Unclear: domainChangeUnclear,
	},
	"DeleteCustomDomainAssociation": {
		Doc: domainReference + "API_DeleteCustomDomainAssociation.html",
		Rules: append(domainChangeRules(deleteDomain, createDomain(), waitDomainCluster), []nativetest.Rule{
			{
				Rule:  "the association exists",
				Break: domainAgainst(deleteDomain()),
				Code:  domainNotFound,
			},
			{
				Rule:  "a deleted association is gone from the cluster",
				Check: domainAgainst(createDomain(), waitDomainCluster, deleteDomain(), waitDomainCluster, describeDomainCluster(domainCluster, "available", "")),
			},
		}...),
		Unclear: domainChangeUnclear,
	},
	"DescribeClusters": {
		Doc: domainReference + "API_DescribeClusters.html",
		Rules: []nativetest.Rule{
			{
				Rule:  "a named cluster exists",
				Break: domainAgainst(describeDomainCluster("missing", "available", "")),
				Code:  registrationClusterNotFound,
			},
			{
				Rule: "MaxRecords is from 20 to 100",
				Break: domainAgainst(func(ctx context.Context, f *domainFake) error {
					_, err := f.DescribeClusters(ctx, &redshift.DescribeClustersInput{MaxRecords: aws.Int32(10)})
					return err
				}),
				Code: "InvalidParameterValue",
			},
			{
				Rule:  "a cluster AWS changes shows its status, such as modifying",
				Check: domainAgainst(createDomain(), describeDomainCluster(domainCluster, "modifying", "db.example.com")),
				Doc:   domainReference + "API_Cluster.html",
			},
		},
		Unclear: "The page doesn't name the error code of an invalid MaxRecords; the fake answers InvalidParameterValue. " +
			"It doesn't say how soon a cluster shows a change of its custom domain. The fake shows it at once.",
	},
}
