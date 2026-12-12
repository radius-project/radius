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

package sagemaker

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker"
	"github.com/aws/aws-sdk-go-v2/service/sagemaker/types"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// hubTestName is a private hub the fake has, and hubTestOther another.
	hubTestName  = "models-hub"
	hubTestOther = "other-hub"

	// hubStoreType keeps the fake's hubs in the store, apart from the references the handler serves.
	hubStoreType = "AWS::SageMaker::Hub"

	// hubTestArnPrefix is the start of the ARNs of the fake's hubs and hub contents.
	hubTestArnPrefix = "arn:aws:sagemaker:us-west-2:123456789012:"

	// publicTestModel and publicTestOther are models in the fake's public hub.
	publicTestModel = "huggingface-llm-falcon-7b-bf16"
	publicTestOther = "meta-textgeneration-llama-3-8b"

	// hubShowsAfter is how many reads of a new reference show it pending before it is available, and of a deleted
	// one show it deleting before it is gone. AWS doesn't document how long a reference takes, so the fake makes the
	// handler wait.
	hubShowsAfter = 2
)

// publicTestArn returns the ARN of the public model with the name.
func publicTestArn(name string) string {
	return "arn:aws:sagemaker:us-west-2:aws:hub-content/SageMakerPublicHub/Model/" + name
}

// publicVersions are the latest versions of the models in the fake's public hub.
var publicVersions = map[string]string{publicTestModel: "2.3.1", publicTestOther: "2.1.0"}

// addHubs adds the fake's private hubs to store.
func addHubs(store *awsfake.CloudControl) {
	for _, hub := range []string{hubTestName, hubTestOther} {
		store.Put(hubStoreType, hub, map[string]any{"HubName": hub})
	}
}

// hubValidation is the code of a value AWS doesn't take, which AWS answered in a run against real AWS.
var hubValidation = fault("ValidationException")

// hubFake is an in-memory SageMaker API for hub content references. It keeps them in an awsfake store, in the type's
// property format, so the suite's Cloud Control sees the same resources, and the hubs under hubStoreType. It follows
// the rules in hubReferenceAPI, and where AWS's docs are silent it takes the side that is harder for the handler: a
// new reference is pending for a few reads before it is available, and a deleted one is deleting for a few reads
// before it is gone.
type hubFake struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// reads counts the reads of each reference since it was created or deleted, and deleting holds the references
	// being deleted.
	reads    map[string]int
	deleting map[string]bool

	// failure is the FailureReason AWS reports for a reference that failed.
	failure string

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int
}

var _ HubAPI = (*hubFake)(nil)

func newHubFake(store *awsfake.CloudControl) *hubFake {
	return &hubFake{store: store, reads: map[string]int{}, deleting: map[string]bool{}, errs: map[string]error{}, calls: map[string]int{}}
}

func (f *hubFake) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// reference returns the stored reference the hub and name give, and its store ID.
func (f *hubFake) reference(hub *string, name *string, contentType types.HubContentType) (string, map[string]any, error) {
	if hub == nil || name == nil || !hubNamePattern.MatchString(*name) || !hubNamePattern.MatchString(*hub) {
		return "", nil, hubValidation
	}
	if contentType != types.HubContentTypeModelReference {
		return "", nil, fault(hubNotFound)
	}
	if f.store.Resource(hubStoreType, *hub) == nil {
		return "", nil, fault(hubNotFound)
	}
	id := *hub + "|" + *name
	stored := f.store.Resource(hubReferenceType, id)
	if stored == nil {
		return "", nil, fault(hubNotFound)
	}
	return id, stored, nil
}

// laterVersion reports whether version a is later than b, comparing each number.
func laterVersion(a string, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range pa {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x > y
		}
	}
	return false
}

func (f *hubFake) CreateHubContentReference(ctx context.Context, in *sagemaker.CreateHubContentReferenceInput, _ ...func(*sagemaker.Options)) (*sagemaker.CreateHubContentReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("CreateHubContentReference"); err != nil {
		return nil, err
	}
	if in.HubName == nil || in.SageMakerPublicHubContentArn == nil || !hubNamePattern.MatchString(*in.HubName) {
		return nil, hubValidation
	}
	if in.MinVersion != nil && !minVersionPattern.MatchString(*in.MinVersion) {
		return nil, hubValidation
	}
	if validTags(in.Tags) != nil {
		return nil, hubValidation
	}
	if f.store.Resource(hubStoreType, *in.HubName) == nil {
		return nil, fault(hubNotFound)
	}
	parts := publicContentArn.FindStringSubmatch(*in.SageMakerPublicHubContentArn)
	if parts == nil {
		return nil, hubValidation
	}
	latest, ok := publicVersions[parts[2]]
	if !ok {
		return nil, fault(hubNotFound)
	}
	if in.MinVersion != nil && laterVersion(*in.MinVersion, latest) {
		return nil, hubValidation
	}
	name := parts[2]
	if in.HubContentName != nil {
		name = *in.HubContentName
	}
	if !hubNamePattern.MatchString(name) {
		return nil, hubValidation
	}
	id := *in.HubName + "|" + name
	if f.store.Resource(hubReferenceType, id) != nil {
		return nil, fault(hubInUse)
	}
	arn := hubTestArnPrefix + "hub-content/" + *in.HubName + "/ModelReference/" + name
	stored := map[string]any{
		"HubName":                      *in.HubName,
		"HubContentName":               name,
		"SageMakerPublicHubContentArn": *in.SageMakerPublicHubContentArn,
		"HubArn":                       hubTestArnPrefix + "hub/" + *in.HubName,
		"HubContentArn":                arn,
		"HubContentStatus":             string(types.HubContentStatusPendingImport),
		"HubContentVersion":            latest,
	}
	if in.MinVersion != nil {
		stored["MinVersion"] = *in.MinVersion
	}
	if len(in.Tags) > 0 {
		stored["Tags"] = awsapi.TagListOf(in.Tags)
	}
	f.store.Put(hubReferenceType, id, stored)
	f.reads[id] = 0
	return &sagemaker.CreateHubContentReferenceOutput{HubArn: aws.String(stored["HubArn"].(string)), HubContentArn: aws.String(arn)}, nil
}

func (f *hubFake) DescribeHubContent(ctx context.Context, in *sagemaker.DescribeHubContentInput, _ ...func(*sagemaker.Options)) (*sagemaker.DescribeHubContentOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DescribeHubContent"); err != nil {
		return nil, err
	}
	id, stored, err := f.reference(in.HubName, in.HubContentName, in.HubContentType)
	if err != nil {
		return nil, err
	}
	f.reads[id]++
	switch {
	case f.deleting[id] && f.reads[id] > hubShowsAfter:
		f.store.Remove(hubReferenceType, id)
		delete(f.deleting, id)
		delete(f.reads, id)
		return nil, fault(hubNotFound)
	case f.deleting[id]:
		stored["HubContentStatus"] = string(types.HubContentStatusDeleting)
	case stored["HubContentStatus"] != string(types.HubContentStatusAvailable) && f.reads[id] > hubShowsAfter:
		stored["HubContentStatus"] = string(types.HubContentStatusAvailable)
	case stored["HubContentStatus"] == string(types.HubContentStatusPendingImport) && f.reads[id] > 1:
		stored["HubContentStatus"] = string(types.HubContentStatusImporting)
	}
	f.store.Put(hubReferenceType, id, stored)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &sagemaker.DescribeHubContentOutput{
		HubName:                      aws.String(awsapi.String(stored, "HubName")),
		HubArn:                       aws.String(awsapi.String(stored, "HubArn")),
		HubContentName:               aws.String(awsapi.String(stored, "HubContentName")),
		HubContentArn:                aws.String(awsapi.String(stored, "HubContentArn") + "/" + awsapi.String(stored, "HubContentVersion")),
		HubContentType:               types.HubContentTypeModelReference,
		HubContentStatus:             types.HubContentStatus(awsapi.String(stored, "HubContentStatus")),
		HubContentVersion:            aws.String(awsapi.String(stored, "HubContentVersion")),
		SageMakerPublicHubContentArn: aws.String(awsapi.String(stored, "SageMakerPublicHubContentArn") + "/" + awsapi.String(stored, "HubContentVersion")),
		ReferenceMinVersion:          optional(awsapi.String(stored, "MinVersion")),
		FailureReason:                optional(f.failure),
		DocumentSchemaVersion:        aws.String("2.0.0"),
		HubContentDocument:           aws.String("{}"),
		CreationTime:                 &now,
	}, nil
}

// optional returns s as an optional string, nil when it is "".
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

func (f *hubFake) UpdateHubContentReference(ctx context.Context, in *sagemaker.UpdateHubContentReferenceInput, _ ...func(*sagemaker.Options)) (*sagemaker.UpdateHubContentReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("UpdateHubContentReference"); err != nil {
		return nil, err
	}
	if in.HubContentType != types.HubContentTypeModelReference {
		return nil, hubValidation
	}
	if in.MinVersion != nil && !minVersionPattern.MatchString(*in.MinVersion) {
		return nil, hubValidation
	}
	id, stored, err := f.reference(in.HubName, in.HubContentName, in.HubContentType)
	if err != nil {
		return nil, err
	}
	if in.MinVersion == nil {
		return nil, hubValidation
	}
	{
		latest := publicVersions[publicContentArn.FindStringSubmatch(awsapi.String(stored, "SageMakerPublicHubContentArn"))[2]]
		if laterVersion(*in.MinVersion, latest) {
			return nil, hubValidation
		}
		stored["MinVersion"] = *in.MinVersion
	}
	f.store.Put(hubReferenceType, id, stored)
	return &sagemaker.UpdateHubContentReferenceOutput{HubArn: aws.String(awsapi.String(stored, "HubArn")), HubContentArn: aws.String(awsapi.String(stored, "HubContentArn"))}, nil
}

func (f *hubFake) DeleteHubContentReference(ctx context.Context, in *sagemaker.DeleteHubContentReferenceInput, _ ...func(*sagemaker.Options)) (*sagemaker.DeleteHubContentReferenceOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteHubContentReference"); err != nil {
		return nil, err
	}
	if in.HubContentType != types.HubContentTypeModelReference {
		return nil, hubValidation
	}
	id, _, err := f.reference(in.HubName, in.HubContentName, in.HubContentType)
	if err != nil {
		return nil, err
	}
	if f.deleting[id] {
		return nil, fault(hubNotFound)
	}
	f.deleting[id] = true
	f.reads[id] = 0
	return &sagemaker.DeleteHubContentReferenceOutput{}, nil
}

// tagged returns the store ID and the stored reference the ARN names. AWS answered a reference's ARN with its version
// at the end with ValidationException in a run against real AWS.
func (f *hubFake) tagged(arn *string) (string, map[string]any, error) {
	if validResourceArn(arn) != nil || versionSuffix.MatchString(*arn) {
		return "", nil, hubValidation
	}
	for _, id := range f.store.List(hubReferenceType) {
		if stored := f.store.Resource(hubReferenceType, id); awsapi.String(stored, "HubContentArn") == *arn && !f.deleting[id] {
			return id, stored, nil
		}
	}
	return "", nil, fault(hubNotFound)
}

func (f *hubFake) AddTags(ctx context.Context, in *sagemaker.AddTagsInput, _ ...func(*sagemaker.Options)) (*sagemaker.AddTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("AddTags"); err != nil {
		return nil, err
	}
	id, stored, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, tag := range awsapi.Tags(stored) {
		tags[tag.Key] = tag.Value
	}
	for _, tag := range in.Tags {
		tags[aws.ToString(tag.Key)] = aws.ToString(tag.Value)
	}
	merged := []types.Tag{}
	for k, v := range tags {
		merged = append(merged, types.Tag{Key: aws.String(k), Value: aws.String(v)})
	}
	if validTags(merged) != nil {
		return nil, hubValidation
	}
	stored["Tags"] = awsapi.TagList(tags)
	f.store.Put(hubReferenceType, id, stored)
	return &sagemaker.AddTagsOutput{Tags: in.Tags}, nil
}

func (f *hubFake) DeleteTags(ctx context.Context, in *sagemaker.DeleteTagsInput, _ ...func(*sagemaker.Options)) (*sagemaker.DeleteTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("DeleteTags"); err != nil {
		return nil, err
	}
	if len(in.TagKeys) == 0 || len(in.TagKeys) > 50 {
		return nil, hubValidation
	}
	id, stored, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	tags := map[string]string{}
	for _, tag := range awsapi.Tags(stored) {
		tags[tag.Key] = tag.Value
	}
	for _, key := range in.TagKeys {
		delete(tags, key)
	}
	if list := awsapi.TagList(tags); list != nil {
		stored["Tags"] = list
	} else {
		delete(stored, "Tags")
	}
	f.store.Put(hubReferenceType, id, stored)
	return &sagemaker.DeleteTagsOutput{}, nil
}

func (f *hubFake) ListTags(ctx context.Context, in *sagemaker.ListTagsInput, _ ...func(*sagemaker.Options)) (*sagemaker.ListTagsOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("ListTags"); err != nil {
		return nil, err
	}
	_, stored, err := f.tagged(in.ResourceArn)
	if err != nil {
		return nil, err
	}
	// AWS pages tags; the fake returns them a page at a time, one tag a page, so the handler must follow NextToken.
	tags := awsapi.SDKTags[types.Tag](awsapi.Tags(stored))
	start := 0
	if in.NextToken != nil {
		start, _ = strconv.Atoi(*in.NextToken)
	}
	out := &sagemaker.ListTagsOutput{}
	if start < len(tags) {
		out.Tags = tags[start : start+1]
		if start+1 < len(tags) {
			out.NextToken = aws.String(strconv.Itoa(start + 1))
		}
	}
	return out, nil
}
