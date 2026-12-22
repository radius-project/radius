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

package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	resources_aws "github.com/radius-project/radius/pkg/ucp/resources/aws"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	awsPlanePrefix   = "/planes/aws/"
	azurePlanePrefix = "/planes/azure/"
	// azurePlane is the Azure plane that Azure Resource Manager IDs, which
	// the deployment engine reports for the resources it calls Azure for
	// directly, are planned under.
	azurePlane = "/planes/azure/azure"
	// awsLookupSuffix ends an AWS read by identifier: a POST to the
	// resource type's collection whose body names the resource.
	awsLookupSuffix = "/:get"
)

// isCloudPath reports whether path is on an AWS or Azure plane.
func isCloudPath(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasPrefix(lower, awsPlanePrefix) || strings.HasPrefix(lower, azurePlanePrefix)
}

// isCloudPair reports whether check is a cloud pair: an action on one AWS or
// Azure resource rather than credential use on a cloud plane, which is a
// catalog permission.
func isCloudPair(check authorization.Check) bool {
	return isCloudPath(check.Target) && !isCredentialUse(check.Permission)
}

// isCredentialUse reports whether permission is credential use on a cloud
// plane.
func isCredentialUse(permission string) bool {
	return strings.EqualFold(permission, "System.AWS/credentials/use/action") ||
		strings.EqualFold(permission, "System.Azure/credentials/use/action")
}

// armToUCP returns an Azure Resource Manager ID under the Azure plane and
// every other ID unchanged.
func armToUCP(id string) string {
	if strings.HasPrefix(strings.ToLower(id), "/subscriptions/") {
		return azurePlane + id
	}
	return id
}

// cloudID parses a cloud-plane path whose segments are all canonical, as
// authorization targets require for the radius plane.
func cloudID(path string) (resources.ID, error) {
	invalid := fmt.Errorf("cloud target %q is not a canonical UCP ID", path)
	if !utf8.ValidString(path) || !strings.HasPrefix(path, "/") || strings.HasSuffix(path, "/") {
		return resources.ID{}, invalid
	}
	for _, part := range strings.Split(path[1:], "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "%\\?#*{}") || strings.ContainsFunc(part, isSpace) {
			return resources.ID{}, invalid
		}
	}
	id, err := resources.Parse(path)
	if err != nil || !id.IsUCPQualified() {
		return resources.ID{}, invalid
	}
	return id, nil
}

// awsAccountRegion reports whether id's scope is an AWS plane, one account
// and one region.
func awsAccountRegion(id resources.ID) bool {
	scopes := id.ScopeSegments()
	return len(scopes) == 3 && strings.EqualFold(scopes[0].Type, resources_aws.PlaneTypeAWS) &&
		strings.EqualFold(scopes[1].Type, "accounts") && strings.EqualFold(scopes[2].Type, "regions")
}

// azureSubscription reports whether id's scope is an Azure plane, one
// subscription and at most one resource group.
func azureSubscription(id resources.ID) bool {
	scopes := id.ScopeSegments()
	return (len(scopes) == 2 || len(scopes) == 3) && strings.EqualFold(scopes[0].Type, "azure") &&
		strings.EqualFold(scopes[1].Type, "subscriptions") &&
		(len(scopes) == 2 || strings.EqualFold(scopes[2].Type, "resourcegroups"))
}

// awsRegional reports whether id is on an AWS plane in one account and region.
func awsRegional(id resources.ID) bool {
	return awsAccountRegion(id) && id.ProviderNamespace() != ""
}

// azureScoped reports whether id is on an Azure plane in one subscription and
// at most one resource group.
func azureScoped(id resources.ID) bool {
	return azureSubscription(id) && id.ProviderNamespace() != ""
}

// awsVerbs maps the methods of an AWS resource route to their verbs.
var awsVerbs = map[string]string{http.MethodGet: AWSPlaneRead, http.MethodPut: AWSPlaneWrite, http.MethodDelete: AWSPlaneDelete}

func awsPlaneRoute(method, path string) (string, string, bool, error) {
	if method == http.MethodPost {
		collection, ok := strings.CutSuffix(path, awsLookupSuffix)
		if !ok {
			return "", "", false, errors.New("the AWS action is not bound to one resource")
		}
		return collection, AWSPlaneRead, true, nil
	}
	verb, ok := awsVerbs[method]
	if !ok {
		return "", "", false, errors.New("the method is not an AWS resource action")
	}
	return path, verb, false, nil
}

// cloudPair returns the exact pair a record plans for a route on the AWS or
// Azure plane: the lowercased resource ID and the action <lowercased
// type>/<read|write|delete>, as AWSPlaneAction forms it. An AWS read by
// identifier, a POST to <collection>/:get, is a read of the lowercased
// collection; the record pins its body. An Azure POST <resource>/<name> is
// <lowercased type>/<lowercased name>/action. Any other cloud route,
// including a list, is outside every record.
func cloudPair(route Route) (authorization.Check, error) {
	outside := fmt.Errorf("cloud route %s %q does not name one cloud resource", route.Method, route.Path)
	lower := strings.ToLower(route.Path)
	switch {
	case strings.HasPrefix(lower, awsPlanePrefix):
		path, verb, lookup, err := awsPlaneRoute(route.Method, route.Path)
		if err != nil {
			return authorization.Check{}, outside
		}
		id, err := cloudID(path)
		if err != nil || !awsRegional(id) || (lookup && !id.IsResourceCollection()) || (!lookup && !resources_aws.IsAWSResource(id)) {
			return authorization.Check{}, outside
		}
		return authorization.Check{Permission: AWSPlaneAction(id, verb), Target: strings.ToLower(path)}, nil
	case strings.HasPrefix(lower, azurePlanePrefix):
		path, action := route.Path, ""
		if route.Method == http.MethodPost {
			index := strings.LastIndex(path, "/")
			path, action = path[:index], path[index+1:]
			if !actionNamePattern.MatchString(action) {
				return authorization.Check{}, outside
			}
		}
		id, err := cloudID(path)
		if err != nil || !id.IsResource() || !azureScoped(id) {
			return authorization.Check{}, outside
		}
		verb, ok := map[string]string{http.MethodGet: "read", http.MethodPut: "write", http.MethodPatch: "write",
			http.MethodDelete: "delete", http.MethodPost: strings.ToLower(action) + "/action"}[route.Method]
		if !ok {
			return authorization.Check{}, outside
		}
		return authorization.Check{Permission: strings.ToLower(id.Type()) + "/" + verb, Target: strings.ToLower(path)}, nil
	}
	return authorization.Check{}, outside
}

// validCloudCheck accepts a cloud pair only in the exact form cloudPair
// returns for the route it names.
func validCloudCheck(check authorization.Check) error {
	invalid := fmt.Errorf("cloud pair %q on %q is not a planned cloud route", check.Permission, check.Target)
	id, err := cloudID(check.Target)
	if err != nil {
		return invalid
	}
	prefix := strings.ToLower(id.Type()) + "/"
	verb, ok := strings.CutPrefix(check.Permission, prefix)
	if !ok {
		return invalid
	}
	var route Route
	switch {
	case verb == AWSPlaneRead && id.IsResourceCollection():
		route = Route{Method: http.MethodPost, Path: check.Target + awsLookupSuffix}
	case verb == AWSPlaneRead:
		route = Route{Method: http.MethodGet, Path: check.Target}
	case verb == AWSPlaneWrite:
		route = Route{Method: http.MethodPut, Path: check.Target}
	case verb == AWSPlaneDelete:
		route = Route{Method: http.MethodDelete, Path: check.Target}
	case strings.HasSuffix(verb, "/action"):
		route = Route{Method: http.MethodPost, Path: check.Target + "/" + strings.TrimSuffix(verb, "/action")}
	default:
		return invalid
	}
	pair, err := cloudPair(route)
	if err != nil || pair != check {
		return invalid
	}
	return nil
}

// planRoute maps a planned write route: a cloud route to its cloud pair, and
// any other route as mapRoute does.
func planRoute(catalog *authorization.Catalog, route Route) ([]authorization.Check, error) {
	if !isCloudPath(route.Path) {
		return mapRoute(catalog, route)
	}
	if route.Method == http.MethodGet {
		return nil, fmt.Errorf("execution routes require a write method")
	}
	if route.Method == http.MethodPost && strings.HasPrefix(strings.ToLower(route.Path), awsPlanePrefix) {
		return nil, fmt.Errorf("an AWS read by identifier is a planned read")
	}
	check, err := cloudPair(route)
	if err != nil {
		return nil, err
	}
	return []authorization.Check{check}, nil
}

// planReads maps planned reads: a cloud read, including an AWS read by
// identifier, to its cloud pair, and any other read as mapReads does.
func planReads(catalog *authorization.Catalog, reads []Route) ([]authorization.Check, error) {
	var checks []authorization.Check
	for _, read := range reads {
		if !isCloudPath(read.Path) {
			mapped, err := mapReads(catalog, []Route{read})
			if err != nil {
				return nil, err
			}
			checks = append(checks, mapped...)
			continue
		}
		lookup := read.Method == http.MethodPost && strings.HasSuffix(read.Path, awsLookupSuffix) &&
			strings.HasPrefix(strings.ToLower(read.Path), awsPlanePrefix)
		if read.Method != http.MethodGet && !lookup {
			return nil, fmt.Errorf("planned reads require the GET method")
		}
		check, err := cloudPair(read)
		if err != nil {
			return nil, err
		}
		checks = append(checks, check)
	}
	return checks, nil
}

// cloudUserChecks returns the checks the user overlay applies to planned
// cloud routes: credential use on each route's plane, as for the same
// request sent directly to UCP. Cloud pairs themselves are not catalog
// permissions, so they bound work but are never user checks.
func cloudUserChecks(catalog *authorization.Catalog, routes []Route) ([]authorization.Check, error) {
	var checks []authorization.Check
	for _, route := range routes {
		if !isCloudPath(route.Path) {
			continue
		}
		mapping, err := catalog.MapRequest(route.Method, route.Path)
		if err != nil {
			return nil, err
		}
		if mapping.Kind != authorization.ResourceRequest || len(mapping.Checks) == 0 {
			return nil, fmt.Errorf("cloud route %q maps to no credential check", route.Path)
		}
		for _, check := range mapping.Checks {
			if !isCredentialUse(check.Permission) {
				return nil, fmt.Errorf("cloud route %q maps to %q, not credential use", route.Path, check.Permission)
			}
			if !slices.Contains(checks, check) {
				checks = append(checks, check)
			}
		}
	}
	return checks, nil
}

// planChecks maps a plan's requests and reads, and returns them with every
// check the approval bounds: the plan's own checks, the reads, the routes and
// credential use for each cloud route, in that order and without duplicates.
func planChecks(catalog *authorization.Catalog, plan DeploymentPlan) (routes, reads, checks []authorization.Check, err error) {
	for _, route := range plan.Requests {
		mapped, err := planRoute(catalog, route)
		if err != nil {
			return nil, nil, nil, err
		}
		routes = append(routes, mapped...)
	}
	if reads, err = planReads(catalog, plan.Reads); err != nil {
		return nil, nil, nil, err
	}
	credentials, err := cloudUserChecks(catalog, slices.Concat(plan.Requests, plan.Reads))
	if err != nil {
		return nil, nil, nil, err
	}
	for _, check := range slices.Concat(plan.Checks, reads, routes, credentials) {
		if !slices.Contains(checks, check) {
			checks = append(checks, check)
		}
	}
	return routes, reads, checks, nil
}

// userChecks returns the checks the user overlay evaluates: every check but
// cloud pairs, which are not catalog permissions. Credential use on each
// cloud route's plane stands for them.
func userChecks(checks []authorization.Check) []authorization.Check {
	return slices.DeleteFunc(slices.Clone(checks), isCloudPair)
}

// checkCloudScope requires an environment of the plan to declare the cloud
// of every cloud pair in checks: the scope the expansion's own environment
// write declares, or else the one the existing environment declares. A plan
// with an Azure resource group requires it to declare Azure. The environment's
// credential, not its declared scope, limits where in that cloud the pairs
// are. A plan without cloud pairs or an Azure resource group reads nothing.
//
// A Radius resource names its own environment, whose credential the broker
// issues for its work. A raw cloud resource names none, so its credential is
// the cloud environment's. A plan with one environment uses it, as before. A
// plan with several returns the one environment whose providers match the
// deployment's providerConfig: it declares every cloud the plan uses, and
// equals each scope the providerConfig names for that cloud. None or more
// than one is GrantScopeExceeded, so the deployment must name the cloud
// scope of exactly one of its environments.
func (a *Authority) checkCloudScope(ctx context.Context, req *http.Request, plan DeploymentPlan, checks []authorization.Check) (string, error) {
	aws, azure := false, plan.AzureScope != ""
	for _, check := range checks {
		if !isCloudPair(check) {
			continue
		}
		lower := strings.ToLower(check.Target)
		aws = aws || strings.HasPrefix(lower, awsPlanePrefix)
		azure = azure || strings.HasPrefix(lower, azurePlanePrefix)
	}
	if !aws && !azure {
		return "", nil
	}
	environments := scopeIDs(plan.Bounds.Environment, plan.Bounds.Environments)
	if len(environments) <= 1 && !slices.ContainsFunc(checks, isCloudPair) {
		// The CLI sends the workspace environment's Azure scope with every
		// deployment, even one into an environment without Azure. With no
		// cloud route the engine only reads that scope's subscription and
		// resource group, as preflight does, so no environment must declare it.
		return "", nil
	}
	if len(environments) == 0 {
		return "", denial(v1.CodeGrantScopeExceeded, req, errors.New("cloud routes require a deployment that names an environment"))
	}
	if len(environments) == 1 {
		scope := plan.EnvironmentScope
		if scope == nil {
			read, err := a.cloudScope(ctx, req, plan, environments[0])
			if err != nil {
				return "", err
			}
			scope = &read
		}
		if plan.AzureScope != "" && !scope.Declares(plan.AzureScope) {
			return "", denial(v1.CodeGrantScopeExceeded, req, errors.New("the deployment's Azure provider requires an environment that declares Azure"))
		}
		for _, check := range checks {
			if isCloudPair(check) && !scope.Declares(check.Target) {
				return "", denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("cloud route %q requires an environment that declares its cloud", check.Target))
			}
		}
		return "", nil
	}
	var matched []string
	for _, environment := range environments {
		scope, err := a.cloudScope(ctx, req, plan, environment)
		if err != nil {
			return "", err
		}
		if (!aws || scope.AWS != "" && (plan.AWSScope == "" || scope.AWS == plan.AWSScope)) &&
			(!azure || scope.Azure != "" && (plan.AzureScope == "" || containsAzureScope(scope.Azure, plan.AzureScope))) {
			matched = append(matched, environment)
		}
	}
	switch len(matched) {
	case 0:
		return "", denial(v1.CodeGrantScopeExceeded, req, errors.New("cloud routes require one of the deployment's environments to declare the cloud scope its providerConfig names"))
	case 1:
		return matched[0], nil
	default:
		return "", denial(v1.CodeGrantScopeExceeded, req, fmt.Errorf("cloud routes match the providers of several of the deployment's environments %v: set providerConfig to the cloud scope of one", matched))
	}
}

// plannedAzureEnvironments returns, sorted, the plan's environments whose own
// write in the expansion declares an Azure provider. The broker issues the
// Azure credential for one of them before that write is saved.
func plannedAzureEnvironments(plan DeploymentPlan) []string {
	environments := scopeIDs(plan.Bounds.Environment, plan.Bounds.Environments)
	var planned []string
	for _, environment := range environments {
		scope, ok := plan.EnvironmentScopes[strings.ToLower(environment)]
		if !ok && len(environments) == 1 && plan.EnvironmentScope != nil {
			scope, ok = *plan.EnvironmentScope, true
		}
		if ok && scope.Azure != "" {
			planned = append(planned, environment)
		}
	}
	slices.Sort(planned)
	return planned
}

// cloudScope returns the cloud scope environment declares: the one the
// expansion's own write declares, else the existing environment's.
func (a *Authority) cloudScope(ctx context.Context, req *http.Request, plan DeploymentPlan, environment string) (CloudScope, error) {
	if scope, ok := plan.EnvironmentScopes[strings.ToLower(environment)]; ok {
		return scope, nil
	}
	if a.options.Environments == nil {
		return CloudScope{}, denial(v1.CodeAuthorizationUnavailable, req, errors.New("cloud routes require an environment scope reader"))
	}
	scope, err := a.options.Environments.CloudScope(ctx, environment)
	if errors.Is(err, ErrEnvironmentNotFound) {
		return CloudScope{}, denial(v1.CodeGrantScopeExceeded, req, err)
	}
	if err != nil {
		return CloudScope{}, denial(v1.CodeAuthorizationUnavailable, req, err)
	}
	return scope, nil
}

// containsAzureScope reports whether an environment's declared Azure scope,
// a subscription or one of its resource groups, is or contains target.
func containsAzureScope(declared, target string) bool {
	return declared == target || strings.HasPrefix(target, declared+"/resourcegroups/") && !strings.Contains(declared, "/resourcegroups/")
}

// CloudScope is the cloud scope an environment's providers declare. Each
// field is a lowercased UCP scope, or empty when the environment declares no
// usable scope for that cloud, which admits no route on it. A declared scope
// is where the engine deploys by default, not a bound: the environment's
// credential limits where routes on that cloud go.
type CloudScope struct {
	// AWS is /planes/aws/aws/accounts/<account>/regions/<region>.
	AWS string
	// Azure is /planes/azure/azure/subscriptions/<subscription>, followed by
	// /resourcegroups/<group> when the environment names a resource group.
	Azure string
}

// Declares reports whether s declares the cloud of the cloud resource target.
func (s CloudScope) Declares(target string) bool {
	lower := strings.ToLower(target)
	return (s.AWS != "" && strings.HasPrefix(lower, awsPlanePrefix)) ||
		(s.Azure != "" && strings.HasPrefix(lower, azurePlanePrefix))
}

// EnvironmentScopes reads the cloud scope an existing environment declares,
// and the environment an existing application's stored record names.
type EnvironmentScopes interface {
	// CloudScope returns ErrEnvironmentNotFound when environment does not
	// exist.
	CloudScope(ctx context.Context, environment string) (CloudScope, error)
	// ApplicationEnvironment returns the environment application's stored
	// record names, or ErrApplicationNotFound when application does not
	// exist.
	ApplicationEnvironment(ctx context.Context, application string) (string, error)
	// ApplicationNamespace returns the Kubernetes namespace application's
	// stored record resolved (see ApplicationKubernetesNamespace), or
	// ErrApplicationNotFound when application does not exist.
	ApplicationNamespace(ctx context.Context, application string) (string, error)
	// KubernetesNamespace returns the Kubernetes namespace environment's
	// stored record names (see EnvironmentKubernetesNamespace), or
	// ErrEnvironmentNotFound when environment does not exist.
	KubernetesNamespace(ctx context.Context, environment string) (string, error)
	// RecipeRegistration returns the recipe environment registers for
	// resourceType under name, or ErrEnvironmentNotFound when environment does
	// not exist and ErrRecipeNotRegistered when it registers none. A
	// Radius.Core environment registers one recipe per type in its recipe
	// packs, so name is not compared there.
	RecipeRegistration(ctx context.Context, environment, resourceType, name string) (RecipeRegistration, error)
}

// RecipeRegistration is a recipe an environment registers for a resource
// type: its template kind, such as bicep or terraform, and template path.
type RecipeRegistration struct {
	Kind         string
	TemplatePath string
}

// ErrRecipeNotRegistered means an environment registers no recipe for a
// resource type and name.
var ErrRecipeNotRegistered = errors.New("the environment registers no recipe for this resource type and name")

// ErrEnvironmentNotFound means a deployment's environment does not exist, so
// it declares no cloud scope.
var ErrEnvironmentNotFound = errors.New("the environment does not exist")

// ErrCloudScopeConflict means an environment body declares one cloud scope
// under several spellings with different values.
var ErrCloudScopeConflict = errors.New("the environment declares conflicting cloud scopes")

// EnvironmentCloudScope returns the cloud scope that an environment body of
// type environmentType declares: properties.providers.aws.scope and
// properties.providers.azure.scope for Applications.Core, and
// properties.providers.aws.{accountId,region} and
// properties.providers.azure.{subscriptionId,resourceGroupName} for
// Radius.Core. The resource providers decode these members by exact name, and
// a body may also carry case variants, so every variant is read and variants
// that disagree are ErrCloudScopeConflict; whichever the provider keeps, the
// scope is the same. A missing or malformed value leaves that cloud empty.
func EnvironmentCloudScope(environmentType string, body []byte) (CloudScope, error) {
	providers := jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "providers")
	aws, azure := jsonMembers(providers, "aws"), jsonMembers(providers, "azure")
	var scope CloudScope
	var err error
	switch {
	case model.SameID(environmentType, "Applications.Core/environments"):
		if scope.AWS, err = foldString(aws, "scope", awsScopeOf); err != nil {
			return CloudScope{}, err
		}
		if scope.Azure, err = foldString(azure, "scope", azureScope); err != nil {
			return CloudScope{}, err
		}
	case model.SameID(environmentType, "Radius.Core/environments"):
		account, err1 := foldString(aws, "accountId", segment)
		region, err2 := foldString(aws, "region", segment)
		subscription, err3 := foldString(azure, "subscriptionId", segment)
		group, err4 := foldString(azure, "resourceGroupName", segment)
		if err := errors.Join(err1, err2, err3, err4); err != nil {
			return CloudScope{}, err
		}
		if account != "" && region != "" {
			scope.AWS = "/planes/aws/aws/accounts/" + account + "/regions/" + region
		}
		if subscription != "" {
			scope.Azure = azurePlane + "/subscriptions/" + subscription
			if group != "" {
				scope.Azure += "/resourcegroups/" + group
			}
		}
	default:
		return CloudScope{}, fmt.Errorf("%q is not an environment type", environmentType)
	}
	return scope, nil
}

// errKubernetesNamespaceConflict means an environment body names its
// Kubernetes namespace several times with different values.
var errKubernetesNamespaceConflict = errors.New("the environment names conflicting Kubernetes namespaces")

// EnvironmentKubernetesNamespace returns the Kubernetes namespace that an
// environment body of type environmentType names:
// properties.compute.namespace when properties.compute.kind is kubernetes for
// Applications.Core, and properties.providers.kubernetes.namespace for
// Radius.Core. defaulted reports a Radius.Core body with a Kubernetes provider
// and no namespace, which the resource provider gives the deployment target's
// default namespace and stores. A body may also carry case variants of each
// member; variants that disagree, a value that is not a string and a name
// that is not a namespace name are errors.
func EnvironmentKubernetesNamespace(environmentType string, body []byte) (namespace string, defaulted bool, err error) {
	properties := jsonMembers([]json.RawMessage{body}, "properties")
	radiusCore := model.SameID(environmentType, "Radius.Core/environments")
	var parent []json.RawMessage
	switch {
	case radiusCore:
		parent = jsonMembers(jsonMembers(properties, "providers"), "kubernetes")
	case model.SameID(environmentType, "Applications.Core/environments"):
		compute := jsonMembers(properties, "compute")
		kind, err := kubernetesString(compute, "kind")
		if err != nil || kind != "kubernetes" {
			return "", false, err
		}
		parent = compute
	default:
		return "", false, fmt.Errorf("%q is not an environment type", environmentType)
	}
	if namespace, err = kubernetesString(parent, "namespace"); err != nil {
		return "", false, err
	}
	if namespace != "" && len(validation.IsDNS1123Label(namespace)) > 0 {
		return "", false, fmt.Errorf("environment Kubernetes namespace %q is not a namespace name", namespace)
	}
	defaulted = namespace == "" && len(parent) > 0 && radiusCore
	return namespace, defaulted, nil
}

// kubernetesString returns the string member name of objects, every case
// variant of which must agree.
func kubernetesString(objects []json.RawMessage, name string) (string, error) {
	var value string
	for i, raw := range jsonMembers(objects, name) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil {
			return "", fmt.Errorf("environment Kubernetes %s is not a string", name)
		}
		if i > 0 && v != value {
			return "", errKubernetesNamespaceConflict
		}
		value = v
	}
	return value, nil
}

// ApplicationRecordEnvironment returns the properties.environment an
// application body names, or empty when it names none. A body may carry case
// variants of either member; variants that disagree, or a value that is not a
// string, are an error.
func ApplicationRecordEnvironment(body []byte) (string, error) {
	found, result := false, ""
	for _, raw := range jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "environment") {
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return "", fmt.Errorf("application environment is not a string")
		}
		if found && !model.SameID(value, result) {
			return "", fmt.Errorf("application names conflicting environments")
		}
		if !found {
			result = value
		}
		found = true
	}
	return result, nil
}

// ApplicationKubernetesNamespace returns the Kubernetes namespace an
// application resolved, which is empty when it has none. body is the
// application's API representation, so the namespace is the Kubernetes
// compute's properties.status.compute.namespace, not the datamodel's
// status.compute.kubernetes.namespace. Every case variant must agree, and the
// namespace must be a namespace name.
func ApplicationKubernetesNamespace(body []byte) (string, error) {
	compute := jsonMembers(jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "status"), "compute")
	kind, err := kubernetesString(compute, "kind")
	if err != nil || kind != "kubernetes" {
		return "", err
	}
	namespace, err := kubernetesString(compute, "namespace")
	if err != nil {
		return "", err
	}
	if namespace != "" && len(validation.IsDNS1123Label(namespace)) > 0 {
		return "", fmt.Errorf("application Kubernetes namespace %q is not a namespace name", namespace)
	}
	return namespace, nil
}

// ApplicationNamespaceExtension returns the namespace an Applications.Core
// application body's kubernetesNamespace extension names, which is empty when
// it has none. Applications RP uses the first such extension; every one the
// body carries, and every case variant of its members, must agree, and the
// namespace must be a namespace name.
func ApplicationNamespaceExtension(body []byte) (string, error) {
	namespace := ""
	for _, raw := range jsonMembers(jsonMembers([]json.RawMessage{body}, "properties"), "extensions") {
		var extensions []json.RawMessage
		if json.Unmarshal(raw, &extensions) != nil {
			continue
		}
		for _, extension := range extensions {
			kind, err := kubernetesString([]json.RawMessage{extension}, "kind")
			if err != nil {
				return "", err
			}
			if kind != "kubernetesNamespace" {
				continue
			}
			value, err := kubernetesString([]json.RawMessage{extension}, "namespace")
			if err != nil {
				return "", err
			}
			if namespace != "" && value != namespace {
				return "", errKubernetesNamespaceConflict
			}
			namespace = value
		}
	}
	if namespace != "" && len(validation.IsDNS1123Label(namespace)) > 0 {
		return "", fmt.Errorf("application Kubernetes namespace %q is not a namespace name", namespace)
	}
	return namespace, nil
}

// foldString returns the normalized string value of every variant of member
// name in objects, which must agree. A value normalize rejects is empty.
func foldString(objects []json.RawMessage, name string, normalize func(string) string) (string, error) {
	found, result := false, ""
	for _, raw := range jsonMembers(objects, name) {
		var value string
		normalized := ""
		if json.Unmarshal(raw, &value) == nil {
			normalized = normalize(value)
		}
		if found && normalized != result {
			return "", ErrCloudScopeConflict
		}
		found, result = true, normalized
	}
	return result, nil
}

// segment returns value lowercased when it is one canonical path segment.
func segment(value string) string {
	if value == "" || value == "." || value == ".." || strings.ContainsAny(value, "/%\\?#*{}") ||
		strings.ContainsFunc(value, isSpace) || !utf8.ValidString(value) {
		return ""
	}
	return strings.ToLower(value)
}

// awsScopeOf returns an AWS environment scope lowercased when it names one
// account and region of an AWS plane.
func awsScopeOf(value string) string {
	if id, err := cloudID(value); err != nil || !id.IsScope() || !awsAccountRegion(id) {
		return ""
	}
	return strings.ToLower(value)
}

// azureScope returns an Azure environment scope, /subscriptions/<id> with an
// optional /resourceGroups/<name>, lowercased under the Azure plane.
func azureScope(value string) string {
	value = armToUCP(value)
	if id, err := cloudID(value); err != nil || !id.IsScope() || !strings.HasPrefix(strings.ToLower(value), azurePlane+"/") ||
		!azureSubscription(id) {
		return ""
	}
	return strings.ToLower(value)
}
