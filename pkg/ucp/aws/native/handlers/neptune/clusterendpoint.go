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

// Package neptune has the native handler for Amazon Neptune custom cluster endpoints, which have no CloudFormation
// type. CloudFormation's AWS::RDS::DBClusterEndpoint makes the same API call, but RDS documents it for Aurora clusters
// only. The Neptune API also serves Amazon RDS and DocumentDB, so the handler checks that an endpoint's cluster runs
// the neptune engine before it reads, changes, or deletes the endpoint.
package neptune

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/neptune"
	"github.com/aws/aws-sdk-go-v2/service/neptune/types"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
)

const (
	// Engine is the engine of every Neptune cluster. Others belong to RDS or DocumentDB.
	Engine = "neptune"

	endpointType = "AWS::Neptune::DBClusterEndpoint"

	// customEndpoint is the EndpointType AWS reports for a custom endpoint. The type the template sets is in
	// CustomEndpointType.
	customEndpoint = "CUSTOM"
)

// API is the part of the Neptune client the handler uses.
type API interface {
	CreateDBClusterEndpoint(ctx context.Context, params *neptune.CreateDBClusterEndpointInput, optFns ...func(*neptune.Options)) (*neptune.CreateDBClusterEndpointOutput, error)
	DescribeDBClusterEndpoints(ctx context.Context, params *neptune.DescribeDBClusterEndpointsInput, optFns ...func(*neptune.Options)) (*neptune.DescribeDBClusterEndpointsOutput, error)
	ModifyDBClusterEndpoint(ctx context.Context, params *neptune.ModifyDBClusterEndpointInput, optFns ...func(*neptune.Options)) (*neptune.ModifyDBClusterEndpointOutput, error)
	DeleteDBClusterEndpoint(ctx context.Context, params *neptune.DeleteDBClusterEndpointInput, optFns ...func(*neptune.Options)) (*neptune.DeleteDBClusterEndpointOutput, error)
	DescribeDBClusters(ctx context.Context, params *neptune.DescribeDBClustersInput, optFns ...func(*neptune.Options)) (*neptune.DescribeDBClustersOutput, error)
	DescribeDBInstances(ctx context.Context, params *neptune.DescribeDBInstancesInput, optFns ...func(*neptune.Options)) (*neptune.DescribeDBInstancesOutput, error)
	ListTagsForResource(ctx context.Context, params *neptune.ListTagsForResourceInput, optFns ...func(*neptune.Options)) (*neptune.ListTagsForResourceOutput, error)
	AddTagsToResource(ctx context.Context, params *neptune.AddTagsToResourceInput, optFns ...func(*neptune.Options)) (*neptune.AddTagsToResourceOutput, error)
	RemoveTagsFromResource(ctx context.Context, params *neptune.RemoveTagsFromResourceInput, optFns ...func(*neptune.Options)) (*neptune.RemoveTagsFromResourceOutput, error)
}

var inRegion = awsapi.InRegion[neptune.Options]

var (
	_ native.Handler            = (*ClusterEndpoint)(nil)
	_ native.IdentifierEncoder  = (*ClusterEndpoint)(nil)
	_ native.IdentifierResolver = (*ClusterEndpoint)(nil)
)

// endpointStates are the states a create and an update wait for. An endpoint is inactive where its cluster can't use
// it, such as a writer endpoint of a read-only secondary cluster in a global database, which is a finished state.
var endpointStates = awsapi.States{Done: []string{"available", "inactive"}}

// ClusterEndpoint serves AWS::Neptune::DBClusterEndpoint. Its identifier is DBClusterEndpointIdentifier, in lowercase
// as Neptune stores it, which UCP generates when the template leaves it out.
type ClusterEndpoint struct {
	api API
}

// NewClusterEndpoint returns the handler for Neptune custom cluster endpoints.
func NewClusterEndpoint(api API) *ClusterEndpoint {
	return &ClusterEndpoint{api: api}
}

// TypeName returns AWS::Neptune::DBClusterEndpoint.
func (h *ClusterEndpoint) TypeName() string {
	return endpointType
}

// Options returns how UCP uses the handler. A change makes the endpoint unusable until Neptune finishes it, so the
// update is disruptive. A create, update, or delete while the endpoint or its cluster is busy waits up to readyTimeout.
func (h *ClusterEndpoint) Options() native.Options {
	return native.Options{
		List:             native.ListRegion,
		Recovery:         native.RecoverByIdentifier,
		NameProperty:     "DBClusterEndpointIdentifier",
		Equivalent:       equivalent,
		DisruptiveUpdate: true,
		ReadyTimeout:     readyTimeout,
	}
}

// sameIdentifier treats an identifier Neptune returns in lowercase, such as graph for Graph, as the same identifier,
// because Neptune stores it that way.
var sameIdentifier = awsapi.CaseInsensitive("DBClusterEndpointIdentifier", "DBClusterIdentifier")

// equivalent treats values Neptune returns in another form than the template sets them as the same values.
func equivalent(path string, template any, current any) bool {
	return sameIdentifier(path, template, current) || sameMembers(path, template, current)
}

// sameMembers treats a list of members AWS returns in another case, such as graph-1 for Graph-1, as the same list,
// because they are DB instance identifiers, which Neptune stores in lowercase.
func sameMembers(path string, template any, current any) bool {
	if path != "StaticMembers" && path != "ExcludedMembers" {
		return false
	}
	t, okT := template.([]any)
	c, okC := current.([]any)
	if !okT || !okC || len(t) != len(c) {
		return false
	}
	lower := func(list []any) []string {
		out := []string{}
		for _, v := range list {
			s, _ := v.(string)
			out = append(out, strings.ToLower(s))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(lower(t), lower(c))
}

// Identifier returns DBClusterEndpointIdentifier in lowercase, as Neptune stores it. UCP calls it before any AWS call,
// so a template with a value of the wrong type, or whose member lists Neptune wouldn't take, is rejected here.
func (h *ClusterEndpoint) Identifier(properties map[string]any) (string, error) {
	if err := validate(properties); err != nil {
		return "", err
	}
	if _, _, err := memberLists(properties); err != nil {
		return "", err
	}
	return strings.ToLower(awsapi.String(properties, "DBClusterEndpointIdentifier")), nil
}

// ResolveIdentifier returns the identifier in lowercase, so a name in another case names the same endpoint.
func (h *ClusterEndpoint) ResolveIdentifier(ctx context.Context, region string, identifier string) (string, error) {
	return strings.ToLower(identifier), nil
}

// cluster returns the cluster with the identifier, as Neptune's API returns it, whatever its engine.
func (h *ClusterEndpoint) cluster(ctx context.Context, region string, identifier string) (*types.DBCluster, error) {
	out, err := h.api.DescribeDBClusters(ctx, &neptune.DescribeDBClustersInput{DBClusterIdentifier: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, "DBClusterNotFoundFault")
	}
	if len(out.DBClusters) == 0 {
		return nil, native.ErrNotFound
	}
	return &out.DBClusters[0], nil
}

// describe returns the custom endpoint with the identifier and its cluster, ErrNotFound, or an OtherProductError when
// its cluster doesn't run neptune.
func (h *ClusterEndpoint) describe(ctx context.Context, region string, identifier string) (*types.DBClusterEndpoint, *types.DBCluster, error) {
	out, err := h.api.DescribeDBClusterEndpoints(ctx, &neptune.DescribeDBClusterEndpointsInput{DBClusterEndpointIdentifier: aws.String(identifier)}, inRegion(region))
	if err != nil {
		return nil, nil, awsapi.NotFound(err, "DBClusterEndpointNotFoundFault")
	}
	i := slices.IndexFunc(out.DBClusterEndpoints, func(e types.DBClusterEndpoint) bool {
		return strings.EqualFold(aws.ToString(e.DBClusterEndpointIdentifier), identifier) && strings.EqualFold(aws.ToString(e.EndpointType), customEndpoint)
	})
	if i < 0 {
		return nil, nil, native.ErrNotFound
	}
	endpoint := &out.DBClusterEndpoints[i]
	cluster, err := h.cluster(ctx, region, aws.ToString(endpoint.DBClusterIdentifier))
	if err != nil {
		return nil, nil, err
	}
	if engine := aws.ToString(cluster.Engine); engine != Engine {
		return nil, nil, &native.OtherProductError{Identifier: identifier, Product: engine}
	}
	return endpoint, cluster, nil
}

// notReady returns NotReady when the endpoint, or for a call that needs it available, its cluster, is busy, or nil.
func notReady(endpoint *types.DBClusterEndpoint, cluster *types.DBCluster, needsCluster bool) error {
	if status := aws.ToString(endpoint.Status); endpointBusy(status) {
		return endpointNotReady(aws.ToString(endpoint.DBClusterEndpointIdentifier), status)
	}
	if status := aws.ToString(cluster.Status); needsCluster && clusterBusyStates.Busy(status) {
		return clusterNotReady(aws.ToString(cluster.DBClusterIdentifier), status)
	}
	return nil
}

// busyAfter returns NotReady when err is Neptune rejecting a call for the state of the endpoint or its cluster, the
// SDK sent the call once, and a new read shows one of them busy, such as a cluster whose backup started after the
// handler read it. A retried call may have been taken by an earlier attempt, which also leaves the endpoint busy, so its
// error stays (see awsapi.Retried). Otherwise, including when the read fails, it returns err.
func (h *ClusterEndpoint) busyAfter(ctx context.Context, region string, identifier string, err error) error {
	if !awsapi.HasCode(err, invalidState...) || awsapi.Retried(err) {
		return err
	}
	endpoint, cluster, describeErr := h.describe(ctx, region, identifier)
	if describeErr != nil {
		return err
	}
	if notReadyErr := notReady(endpoint, cluster, true); notReadyErr != nil {
		return notReadyErr
	}
	return err
}

// busyMember returns NotReady when one of members, DB instance identifiers in lowercase, is an instance of the cluster
// that is busy and will be available on its own, such as one that is creating, backing-up, or rebooting, or nil.
// Neptune rejects a create or change of an endpoint whose member isn't available with InvalidDBInstanceState. A member
// that isn't an instance of the cluster, or a read that fails, gives nil, so AWS decides.
func (h *ClusterEndpoint) busyMember(ctx context.Context, region string, cluster string, members []string) error {
	if len(members) == 0 {
		return nil
	}
	// Neptune stores the cluster's identifier in lowercase, and the page doesn't say whether the filter ignores case.
	input := &neptune.DescribeDBInstancesInput{Filters: []types.Filter{{Name: aws.String("db-cluster-id"), Values: []string{strings.ToLower(cluster)}}}}
	for {
		page, err := h.api.DescribeDBInstances(ctx, input, inRegion(region))
		if err != nil {
			return nil
		}
		for _, instance := range page.DBInstances {
			id, status := aws.ToString(instance.DBInstanceIdentifier), aws.ToString(instance.DBInstanceStatus)
			if slices.Contains(members, strings.ToLower(id)) && instanceBusyStates.Busy(status) {
				return memberNotReady(id, status)
			}
		}
		if input.Marker = page.Marker; input.Marker == nil {
			return nil
		}
	}
}

// Read returns the endpoint's properties.
func (h *ClusterEndpoint) Read(ctx context.Context, region string, identifier string) (map[string]any, error) {
	endpoint, _, err := h.describe(ctx, region, identifier)
	if err != nil {
		return nil, err
	}
	return h.properties(ctx, region, endpoint)
}

func (h *ClusterEndpoint) properties(ctx context.Context, region string, e *types.DBClusterEndpoint) (map[string]any, error) {
	tags, err := h.api.ListTagsForResource(ctx, &neptune.ListTagsForResourceInput{ResourceName: e.DBClusterEndpointArn}, inRegion(region))
	if err != nil {
		return nil, err
	}
	// An endpoint always has both lists, so a template that sets one to [] matches AWS instead of sending a change,
	// which would make the endpoint unusable until Neptune finishes it.
	// Tags is always there too, empty when the endpoint has none, so a template that sets Tags to [] matches.
	properties := map[string]any{"StaticMembers": anyList(e.StaticMembers), "ExcludedMembers": anyList(e.ExcludedMembers), "Tags": []any{}}
	for name, value := range map[string]*string{
		"DBClusterEndpointIdentifier":         e.DBClusterEndpointIdentifier,
		"DBClusterIdentifier":                 e.DBClusterIdentifier,
		"EndpointType":                        e.CustomEndpointType,
		"DBClusterEndpointArn":                e.DBClusterEndpointArn,
		"DBClusterEndpointResourceIdentifier": e.DBClusterEndpointResourceIdentifier,
		"Endpoint":                            e.Endpoint,
		"Status":                              e.Status,
	} {
		if v := aws.ToString(value); v != "" {
			properties[name] = v
		}
	}
	if list := awsapi.TagListOf(tags.TagList); len(list) > 0 {
		properties["Tags"] = list
	}
	return properties, nil
}

// endpointTypes are the values of EndpointType, and maxIdentifierLength is the longest DBClusterEndpointIdentifier
// Neptune takes.
var endpointTypes = []string{"READER", "WRITER", "ANY"}

const maxIdentifierLength = 63

// wrongType is the failure for a property whose value has the wrong type, so it is never sent as an empty value or left
// out.
func wrongType(path string, want string) error {
	return &native.Failure{
		Message:     fmt.Sprintf("%s of an AWS::Neptune::DBClusterEndpoint must be %s", path, want),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// validate checks that each value of the template other than the member lists, which memberLists checks, has its
// schema's type.
func validate(properties map[string]any) error {
	for _, name := range []string{"DBClusterEndpointIdentifier", "DBClusterIdentifier", "EndpointType"} {
		if value, ok := properties[name]; ok && value != nil {
			if _, ok := value.(string); !ok {
				return wrongType(name, "a string")
			}
		}
	}
	if t := awsapi.String(properties, "EndpointType"); t != "" && !slices.Contains(endpointTypes, t) {
		return wrongType("EndpointType", "READER, WRITER, or ANY")
	}
	if id := awsapi.String(properties, "DBClusterEndpointIdentifier"); len(id) > maxIdentifierLength {
		return wrongType("DBClusterEndpointIdentifier", fmt.Sprintf("at most %d characters", maxIdentifierLength))
	}
	if value, ok := properties["Tags"]; ok && value != nil {
		tags, ok := value.([]any)
		if !ok {
			return wrongType("Tags", "a list of tags")
		}
		for _, item := range tags {
			tag, ok := item.(map[string]any)
			if !ok {
				return wrongType("Tags", "a list of tags")
			}
			if _, ok := tag["Key"].(string); !ok {
				return wrongType("Each tag's Key", "a string")
			}
			if value, ok := tag["Value"]; ok && value != nil {
				if _, ok := value.(string); !ok {
					return wrongType("Each tag's Value", "a string")
				}
			}
		}
	}
	return nil
}

// nonEmpty are the properties AWS needs, so "" can't mean left out, with what to set instead. Only Create and Update
// check them: Identifier reads "" as before, because it also reads `existing` lookups.
var nonEmpty = map[string]string{
	"DBClusterIdentifier": "set the identifier of a Neptune cluster",
	"EndpointType":        "set READER, WRITER, or ANY",
}

// checkNonEmpty rejects the first of names, in order, that is in nonEmpty and that properties set to "".
func checkNonEmpty(properties map[string]any, names []string) error {
	for _, name := range slices.Sorted(slices.Values(names)) {
		if want, ok := nonEmpty[name]; ok && awsapi.SetsEmpty(properties, name) {
			return awsapi.Empty(name, want)
		}
	}
	return nil
}

// bothMembers is the failure for a template that sets StaticMembers and ExcludedMembers, which Neptune doesn't allow.
var bothMembers = &native.Failure{
	Message:     "an AWS::Neptune::DBClusterEndpoint can set StaticMembers or ExcludedMembers, not both",
	ClientError: true,
	Outcome:     native.OutcomeRejected,
}

// memberList returns the member list name of properties, or nil when it is absent or empty. A value that isn't a list
// of strings is a client failure, so it is never sent as a shorter list.
func memberList(properties map[string]any, name string) ([]string, error) {
	value, ok := properties[name]
	if !ok || value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	out := []string{}
	for _, v := range list {
		s, isString := v.(string)
		ok = ok && isString
		// Neptune stores DB instance identifiers in lowercase, and rejects a member in another case.
		out = append(out, strings.ToLower(s))
	}
	if !ok {
		return nil, &native.Failure{
			Message:     fmt.Sprintf("%s of an AWS::Neptune::DBClusterEndpoint must be a list of DB instance identifiers", name),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// memberLists returns the static and excluded members of properties, and fails for a template that sets both.
func memberLists(properties map[string]any) ([]string, []string, error) {
	static, err := memberList(properties, "StaticMembers")
	if err != nil {
		return nil, nil, err
	}
	excluded, err := memberList(properties, "ExcludedMembers")
	if err != nil {
		return nil, nil, err
	}
	if len(static) > 0 && len(excluded) > 0 {
		return nil, nil, bothMembers
	}
	return static, excluded, nil
}

// Create creates the endpoint, after checking that DBClusterIdentifier names a Neptune cluster: the API would also
// make an endpoint of an Aurora or DocumentDB cluster. A busy cluster or member instance returns NotReady, and AWS
// makes nothing.
func (h *ClusterEndpoint) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	if err := validate(request.Properties); err != nil {
		return "", err
	}
	if err := checkNonEmpty(request.Properties, slices.Collect(maps.Keys(nonEmpty))); err != nil {
		return "", err
	}
	static, excluded, err := memberLists(request.Properties)
	if err != nil {
		return "", err
	}
	clusterID := awsapi.String(request.Properties, "DBClusterIdentifier")
	cluster, err := h.cluster(ctx, request.Region, clusterID)
	if err != nil {
		return "", err
	}
	if engine := aws.ToString(cluster.Engine); engine != Engine {
		return "", &native.Failure{
			Message:     fmt.Sprintf("DBClusterIdentifier %q names a cluster of another product (%s), not a Neptune cluster", clusterID, engine),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	if status := aws.ToString(cluster.Status); clusterBusyStates.Busy(status) {
		return "", clusterNotReady(clusterID, status)
	}
	members := slices.Concat(static, excluded)
	if err := h.busyMember(ctx, request.Region, clusterID, members); err != nil {
		return "", err
	}
	// The input reads each property by its exact name, as the check above does, so a key in another case, which a
	// case-insensitive decode would also take, can't send the create to another cluster.
	input := &neptune.CreateDBClusterEndpointInput{
		DBClusterEndpointIdentifier: aws.String(awsapi.String(request.Properties, "DBClusterEndpointIdentifier")),
		DBClusterIdentifier:         aws.String(clusterID),
		EndpointType:                aws.String(awsapi.String(request.Properties, "EndpointType")),
		StaticMembers:               static,
		ExcludedMembers:             excluded,
		Tags:                        awsapi.SDKTags[types.Tag](awsapi.Tags(request.Properties)),
	}
	identifier := strings.ToLower(aws.ToString(input.DBClusterEndpointIdentifier))
	_, err = h.api.CreateDBClusterEndpoint(ctx, input, inRegion(request.Region), noRetry)
	if awsapi.HasCode(err, "DBClusterEndpointAlreadyExistsFault") {
		return "", nameTaken(err)
	}
	if awsapi.HasCode(err, "InvalidDBClusterStateFault") && !awsapi.Retried(err) {
		// AWS made nothing, so a cluster that is busy now, such as one whose backup started after the read above,
		// makes the create wait, and the identifier doesn't go back.
		if cluster, readErr := h.cluster(ctx, request.Region, clusterID); readErr == nil && clusterBusyStates.Busy(aws.ToString(cluster.Status)) {
			return "", clusterNotReady(clusterID, aws.ToString(cluster.Status))
		}
	}
	if awsapi.HasCode(err, "InvalidDBInstanceState") && !awsapi.Retried(err) {
		// The same for a member that is busy now, such as one whose reboot started after the read above.
		if notReady := h.busyMember(ctx, request.Region, clusterID, members); notReady != nil {
			return "", notReady
		}
	}
	if err != nil {
		// The create reached AWS, which may have made the endpoint, so the identifier goes back with the error.
		return identifier, awsapi.Rejected(err)
	}
	return identifier, nil
}

// nameTaken returns the failure of a create AWS answered with DBClusterEndpointAlreadyExistsFault. UCP reads AWS by the
// identifier before it creates an endpoint, and the SDK sends the create once, so the endpoint isn't one this call
// made: it appeared since the read. AWS changed nothing, so the create is rejected, and its identifier doesn't go
// back. UCP then drops the record of a first create, so a later delete can't remove an endpoint Radius didn't make,
// and keeps the record of a create it sent again, whose earlier attempt may have made the endpoint.
func nameTaken(err error) error {
	return &native.Failure{
		Message:     "AWS already has a Neptune custom endpoint with the DBClusterEndpointIdentifier, which this deploy didn't create, so it changed nothing. Deploy again to manage it, or choose another name: " + err.Error(),
		ClientError: true,
		Outcome:     native.OutcomeRejected,
	}
}

// Update adds and removes tags, then changes the endpoint type and members with ModifyDBClusterEndpoint. It sends a
// member list only when the template changes what AWS has, and sends the other list empty only when Neptune must clear
// it to take the new one, so a list the template leaves out keeps the members AWS has. Neptune can't remove the last
// member list, so a template that removes it is rejected. A busy endpoint, or a busy cluster or member instance the
// modify sends, returns NotReady, and AWS changes nothing (see busyAfter and busyMember).
func (h *ClusterEndpoint) Update(ctx context.Context, request native.UpdateRequest) error {
	if err := validate(request.Desired); err != nil {
		return err
	}
	if err := checkNonEmpty(request.Desired, awsapi.Changed(request)); err != nil {
		return err
	}
	static, excluded, err := memberLists(request.Desired)
	if err != nil {
		return err
	}
	endpoint, cluster, err := h.describe(ctx, request.Region, request.Identifier)
	if err != nil {
		return err
	}
	opt := inRegion(request.Region)
	changed := awsapi.Changed(request)
	input := &neptune.ModifyDBClusterEndpointInput{DBClusterEndpointIdentifier: aws.String(request.Identifier)}
	modify := false
	if slices.Contains(changed, "EndpointType") {
		input.EndpointType = aws.String(awsapi.String(request.Desired, "EndpointType"))
		modify = true
	}
	setStatic := slices.Contains(changed, "StaticMembers") && !sameMembers("StaticMembers", anyList(static), anyList(endpoint.StaticMembers))
	setExcluded := slices.Contains(changed, "ExcludedMembers") && !sameMembers("ExcludedMembers", anyList(excluded), anyList(endpoint.ExcludedMembers))
	if (setStatic || setExcluded) && len(static) == 0 && len(excluded) == 0 {
		// Neptune keeps a member list ModifyDBClusterEndpoint sends empty, unless the call sets the other list.
		return &native.Failure{
			Message:     fmt.Sprintf("Neptune can't remove the last member list of the custom endpoint %q. Set StaticMembers or ExcludedMembers, or delete the endpoint and deploy it again", request.Identifier),
			ClientError: true,
			Outcome:     native.OutcomeRejected,
		}
	}
	if setStatic || (setExcluded && len(excluded) > 0) {
		input.StaticMembers = nonNil(static)
		modify = true
	}
	if setExcluded || (setStatic && len(static) > 0) {
		input.ExcludedMembers = nonNil(excluded)
		modify = true
	}
	// Tags first: Neptune rejects tag changes while the modify below leaves the endpoint modifying.
	calls := []func() error{}
	if slices.Contains(changed, "Tags") {
		calls = append(calls, h.tagCalls(ctx, endpoint.DBClusterEndpointArn, request, opt)...)
	}
	if modify {
		calls = append(calls, func() error {
			_, err := h.api.ModifyDBClusterEndpoint(ctx, input, opt, noRetry)
			return err
		})
	}
	if len(calls) == 0 {
		return nil
	}
	// The states of the cluster and the members the modify sends matter only to the modify, but they are checked
	// before the tags so they don't change and then the modify fail.
	if err := notReady(endpoint, cluster, modify); err != nil {
		return err
	}
	clusterID, members := aws.ToString(endpoint.DBClusterIdentifier), slices.Concat(input.StaticMembers, input.ExcludedMembers)
	if err := h.busyMember(ctx, request.Region, clusterID, members); err != nil {
		return err
	}
	// Only the first call can wait: after it, AWS has changed something.
	first := calls[0]
	calls[0] = func() error {
		err := h.busyAfter(ctx, request.Region, request.Identifier, first())
		if awsapi.HasCode(err, "InvalidDBInstanceState") && !awsapi.Retried(err) {
			if notReady := h.busyMember(ctx, request.Region, clusterID, members); notReady != nil {
				return notReady
			}
		}
		return err
	}
	return awsapi.Rejected(awsapi.Calls(calls...))
}

// noRetry makes the SDK send a call once. A ModifyDBClusterEndpoint whose response was lost left the endpoint
// modifying, so a retry would get InvalidDBClusterEndpointStateFault, which reads as a change AWS rejected, and a
// CreateDBClusterEndpoint retry would get DBClusterEndpointAlreadyExistsFault for the endpoint it made. Without the
// retry, the error leaves the outcome unknown, and the next deploy reads what AWS has.
func noRetry(o *neptune.Options) {
	o.RetryMaxAttempts = 1
}

// anyList returns list as a JSON list.
func anyList(list []string) []any {
	out := []any{}
	for _, v := range list {
		out = append(out, v)
	}
	return out
}

// nonNil returns list, or an empty list for nil, which the SDK sends as an empty list so Neptune clears it.
func nonNil(list []string) []string {
	if list == nil {
		return []string{}
	}
	return list
}

// tagCalls returns the calls that add and remove tags to go from the request's current tags to the desired ones.
func (h *ClusterEndpoint) tagCalls(ctx context.Context, arn *string, request native.UpdateRequest, opt func(*neptune.Options)) []func() error {
	set, remove := awsapi.TagChanges(awsapi.Tags(request.Current), awsapi.Tags(request.Desired))
	calls := []func() error{}
	if len(set) > 0 {
		calls = append(calls, func() error {
			_, err := h.api.AddTagsToResource(ctx, &neptune.AddTagsToResourceInput{ResourceName: arn, Tags: awsapi.SDKTags[types.Tag](set)}, opt)
			return err
		})
	}
	if len(remove) > 0 {
		calls = append(calls, func() error {
			_, err := h.api.RemoveTagsFromResource(ctx, &neptune.RemoveTagsFromResourceInput{ResourceName: arn, TagKeys: remove}, opt)
			return err
		})
	}
	return calls
}

// Delete deletes the endpoint. An endpoint AWS is already deleting had a delete reach AWS before, so the delete
// succeeds. A busy endpoint or cluster returns NotReady, and AWS changes nothing (see busyAfter).
func (h *ClusterEndpoint) Delete(ctx context.Context, region string, identifier string) error {
	endpoint, cluster, err := h.describe(ctx, region, identifier)
	if err != nil {
		return err
	}
	if strings.EqualFold(aws.ToString(endpoint.Status), "deleting") {
		return nil
	}
	if err := notReady(endpoint, cluster, true); err != nil {
		return err
	}
	_, err = h.api.DeleteDBClusterEndpoint(ctx, &neptune.DeleteDBClusterEndpointInput{DBClusterEndpointIdentifier: aws.String(identifier)}, inRegion(region))
	if awsapi.HasCode(err, invalidState...) {
		endpoint, cluster, describeErr := h.describe(ctx, region, identifier)
		if describeErr != nil && awsapi.Retried(err) && !errors.Is(describeErr, native.ErrNotFound) {
			return awsapi.Unconfirmed("delete", err, describeErr)
		}
		if describeErr != nil {
			return describeErr
		}
		if strings.EqualFold(aws.ToString(endpoint.Status), "deleting") {
			return nil
		}
		if notReadyErr := notReady(endpoint, cluster, true); notReadyErr != nil && !awsapi.Retried(err) {
			return notReadyErr
		}
	}
	return awsapi.Rejected(awsapi.NotFound(err, "DBClusterEndpointNotFoundFault"))
}

// List returns every custom endpoint of a Neptune cluster in the region. Endpoints of other products' clusters are
// left out.
func (h *ClusterEndpoint) List(ctx context.Context, region string) ([]native.Resource, error) {
	clusters := []string{}
	clustersInput := &neptune.DescribeDBClustersInput{Filters: []types.Filter{{Name: aws.String("engine"), Values: []string{Engine}}}}
	for {
		page, err := h.api.DescribeDBClusters(ctx, clustersInput, inRegion(region))
		if err != nil {
			return nil, err
		}
		for _, c := range page.DBClusters {
			if aws.ToString(c.Engine) == Engine {
				clusters = append(clusters, strings.ToLower(aws.ToString(c.DBClusterIdentifier)))
			}
		}
		if clustersInput.Marker = page.Marker; clustersInput.Marker == nil {
			break
		}
	}

	out := []native.Resource{}
	input := &neptune.DescribeDBClusterEndpointsInput{Filters: []types.Filter{{Name: aws.String("db-cluster-endpoint-type"), Values: []string{"custom"}}}}
	for {
		page, err := h.api.DescribeDBClusterEndpoints(ctx, input, inRegion(region))
		if err != nil {
			return nil, err
		}
		for i := range page.DBClusterEndpoints {
			e := &page.DBClusterEndpoints[i]
			if !strings.EqualFold(aws.ToString(e.EndpointType), customEndpoint) || !slices.Contains(clusters, strings.ToLower(aws.ToString(e.DBClusterIdentifier))) {
				continue
			}
			properties, err := h.properties(ctx, region, e)
			if err != nil {
				return nil, err
			}
			out = append(out, native.Resource{Identifier: aws.ToString(e.DBClusterEndpointIdentifier), Properties: properties})
		}
		if input.Marker = page.Marker; input.Marker == nil {
			return out, nil
		}
	}
}

// Progress reads the endpoint's status. A create or update waits for available, and a delete for the endpoint to be
// gone.
func (h *ClusterEndpoint) Progress(ctx context.Context, region string, identifier string, op native.Operation) (native.Progress, error) {
	endpoint, _, err := h.describe(ctx, region, identifier)
	if err != nil {
		return native.Progress{}, err
	}
	status := aws.ToString(endpoint.Status)
	if op == native.OperationDelete {
		return native.Progress{State: status, Waiting: "deleted"}, nil
	}
	return endpointStates.Progress(status), nil
}
