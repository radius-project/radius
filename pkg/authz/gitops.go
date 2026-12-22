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

package authz

import (
	"bytes"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"

	v1 "github.com/radius-project/radius/pkg/armrpc/api/v1"
	"go.yaml.in/yaml/v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// RuleGitOpsSource identifies denials from the administrator-trusted GitOps source registry:
// an unregistered source, a source URL that differs from its registration, or a destination
// namespace the source is not permitted to write.
const RuleGitOpsSource = "gitops-source"

// GitOpsSources lists the administrator-trusted GitOps sources. Load it only from trusted
// service configuration, never from workload annotations, GitRepository objects or Git content.
type GitOpsSources []GitOpsSource

// GitOpsSource registers one Flux GitRepository, pins its Git URL and lists the namespaces its
// configuration may write DeploymentTemplates to. It grants no deployment targets: each
// destination still needs its own namespace mapping.
type GitOpsSource struct {
	// Namespace is the GitRepository's namespace.
	Namespace string `yaml:"namespace"`
	// Name is the GitRepository's name.
	Name string `yaml:"name"`
	// URL is the Git URL the GitRepository must use, compared after normalization.
	URL string `yaml:"url"`
	// Revision is the administrator's positive, monotonically increasing version of this entry.
	Revision int64 `yaml:"revision"`
	// Destinations are the namespaces the source may write. Remove the entry to revoke it.
	Destinations []string `yaml:"destinations"`
}

// UnmarshalYAML validates the complete registry at config load. It rejects unknown fields and
// non-integer revisions, which YAML would otherwise coerce from floats.
func (s *GitOpsSources) UnmarshalYAML(node *yaml.Node) error {
	for _, item := range node.Content {
		var fields map[string]yaml.Node
		if err := item.Decode(&fields); err != nil {
			return err
		}
		if revision := fields["revision"]; revision.ShortTag() != "!!int" {
			return fmt.Errorf("gitops source revision must be a positive integer")
		}
	}
	data, err := yaml.Marshal(node)
	if err != nil {
		return err
	}
	type rawSources GitOpsSources
	var decoded rawSources
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	if _, err := (Options{GitOpsSources: GitOpsSources(decoded)}).NewGitOpsSourcePolicy(); err != nil {
		return err
	}
	*s = GitOpsSources(decoded)
	return nil
}

// GitOpsSourcePolicy is an immutable registry snapshot, safe for concurrent checks. A nil
// policy reports every source as unavailable; the zero value denies every source. It does not
// verify the live source object's UID, content or artifact; callers must check continuity.
type GitOpsSourcePolicy struct {
	sources map[string]*GitOpsSourceGrant
}

// GitOpsSourceGrant is one registered source's authority. The zero value permits no destination.
type GitOpsSourceGrant struct {
	url          string
	revision     int64
	destinations map[string]struct{}
}

// NewGitOpsSourcePolicy validates and copies this installation's GitOps source registry without
// doing I/O. Neither a source nor a destination may be a reserved controller source namespace
// (see IsControllerSourceNamespace), because templates are written to this cluster.
func (o Options) NewGitOpsSourcePolicy() (*GitOpsSourcePolicy, error) {
	policy := &GitOpsSourcePolicy{sources: make(map[string]*GitOpsSourceGrant, len(o.GitOpsSources))}
	for _, source := range o.GitOpsSources {
		if problems := validation.IsDNS1123Label(source.Namespace); len(problems) != 0 {
			return nil, fmt.Errorf("invalid gitops source namespace %q: %s", source.Namespace, strings.Join(problems, ", "))
		}
		if problems := validation.IsDNS1123Subdomain(source.Name); len(problems) != 0 {
			return nil, fmt.Errorf("invalid gitops source name %q: %s", source.Name, strings.Join(problems, ", "))
		}
		key := source.Namespace + "/" + source.Name
		if o.IsControllerSourceNamespace(source.Namespace) {
			return nil, fmt.Errorf("gitops source %q cannot be in the control-plane namespace", key)
		}
		if _, ok := policy.sources[key]; ok {
			return nil, fmt.Errorf("gitops source %q is registered more than once", key)
		}
		if source.Revision <= 0 {
			return nil, fmt.Errorf("gitops source %q requires a positive revision", key)
		}
		normalized, err := NormalizeGitOpsURL(source.URL)
		if err != nil {
			return nil, fmt.Errorf("gitops source %q: %w", key, err)
		}
		if len(source.Destinations) == 0 {
			return nil, fmt.Errorf("gitops source %q requires at least one destination namespace; remove the entry to revoke it", key)
		}
		grant := &GitOpsSourceGrant{
			url:          normalized,
			revision:     source.Revision,
			destinations: make(map[string]struct{}, len(source.Destinations)),
		}
		for _, destination := range source.Destinations {
			if problems := validation.IsDNS1123Label(destination); len(problems) != 0 {
				return nil, fmt.Errorf("gitops source %q has invalid destination namespace %q: %s", key, destination, strings.Join(problems, ", "))
			}
			if o.IsControllerSourceNamespace(destination) {
				return nil, fmt.Errorf("gitops source %q cannot write to the control-plane namespace %q", key, destination)
			}
			if _, ok := grant.destinations[destination]; ok {
				return nil, fmt.Errorf("gitops source %q lists destination namespace %q more than once", key, destination)
			}
			grant.destinations[destination] = struct{}{}
		}
		policy.sources[key] = grant
	}
	return policy, nil
}

// Source returns the grant for the source namespace/name when its URL matches the registration.
// It has no side effects; pass a denial to Apply for off/dryRun/enforce semantics. A nil policy
// returns an AuthorizationUnavailable denial; an unregistered source or a URL mismatch returns an
// AuthorizationFailed denial with RuleGitOpsSource.
func (p *GitOpsSourcePolicy) Source(action, namespace, name, rawURL string) (*GitOpsSourceGrant, Decision) {
	decision := Decision{Code: v1.CodeAuthorizationFailed, Action: action, Target: namespace + "/" + name, Rule: RuleGitOpsSource}
	if p == nil {
		decision.Code = v1.CodeAuthorizationUnavailable
		return nil, decision
	}
	grant, ok := p.sources[decision.Target]
	if !ok {
		return nil, decision
	}
	normalized, err := NormalizeGitOpsURL(rawURL)
	if err != nil || normalized != grant.url {
		return nil, decision
	}
	decision.Allowed = true
	return grant, decision
}

// Revision returns the administrator revision of the registered source.
func (g *GitOpsSourceGrant) Revision() int64 {
	if g == nil {
		return 0
	}
	return g.revision
}

// CheckDestination reports whether the source may write to namespace. It checks only the source
// registry; callers must also apply the namespace mapping and control-plane admission checks.
func (g *GitOpsSourceGrant) CheckDestination(action, namespace string) Decision {
	decision := Decision{Code: v1.CodeAuthorizationFailed, Action: action, Target: "namespace:" + namespace, Rule: RuleGitOpsSource}
	if g == nil {
		return decision
	}
	_, decision.Allowed = g.destinations[namespace]
	return decision
}

// NormalizeGitOpsURL returns the comparison form of a Flux GitRepository URL: an http, https or
// ssh URL with a host and a clean path, without a password, query or fragment. Scheme and host
// are lowercased and a default port is dropped. The user name and path are compared exactly, so
// "repo" and "repo.git" differ. Errors never include the URL, which may hold credentials.
func NormalizeGitOpsURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid git URL")
	}
	scheme := strings.ToLower(u.Scheme)
	defaultPort := map[string]string{"https": "443", "http": "80", "ssh": "22"}[scheme]
	switch {
	case defaultPort == "":
		return "", fmt.Errorf("git URL must use https, http or ssh")
	case u.Opaque != "" || u.Host == "":
		return "", fmt.Errorf("git URL requires a host")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#"):
		return "", fmt.Errorf("git URL must not have a query or fragment")
	}
	if _, hasPassword := u.User.Password(); hasPassword {
		return "", fmt.Errorf("git URL must not contain a password")
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" && port != defaultPort {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	repoPath := u.EscapedPath()
	if repoPath == "" || repoPath == "/" || path.Clean(repoPath) != repoPath {
		return "", fmt.Errorf("git URL requires a clean repository path")
	}
	user := ""
	if u.User != nil {
		user = u.User.String() + "@"
	}
	return scheme + "://" + user + host + repoPath, nil
}
