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
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/radius-project/radius/pkg/components/database"
)

// MaxOwnerChain is the most verified owners a provenance envelope may carry.
const MaxOwnerChain = 8

const maxAuditLength = 2048

var (
	clusterIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$`)
	labelPattern     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	subdomainPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	kindPattern      = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)
	versionPattern   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	digestPattern    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ErrSourceChanged means a record's source object or a verified owner no
// longer exists with the recorded UID, or its ownership changed. The record
// grants nothing more; it is never rebound to the new object.
var ErrSourceChanged = errors.New("execution record source object changed")

// SourceVerifier is the live check of a provenance envelope against the
// cluster it names. Implementations read the cluster through a trusted
// adapter, never from the request, and must confirm that the namespace, the
// source object and every owner exist with the recorded UIDs and that each
// owner still owns the next object in the chain. A missing, recreated or
// re-owned object returns an error matching ErrSourceChanged; any other
// failure is returned as-is. No implementation is provided here.
type SourceVerifier interface {
	VerifySource(context.Context, Provenance) error
}

// NamespaceKey identifies a namespace by name and UID. A recreated namespace
// has a new UID and is a different namespace.
type NamespaceKey struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

// ObjectKey identifies a cluster object. Group and Kind identify the type; API
// version is not part of identity. Namespace is empty for a cluster-scoped
// object. Equality is exact and case-sensitive.
type ObjectKey struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

// SourceSnapshot optionally binds the reconcile that requested the record. It
// is not identity: a recreated object with an equal snapshot is still a
// different object.
type SourceSnapshot struct {
	ResourceVersion string `json:"resourceVersion,omitempty"`
	Generation      int64  `json:"generation,omitempty"`
	SpecDigest      string `json:"specDigest,omitempty"`
}

// SourceAudit is audit-only metadata. It is never identity, verification or
// a grant.
type SourceAudit struct {
	GitURL   string `json:"gitUrl,omitempty"`
	Revision string `json:"revision,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Provenance binds a controller-submitted record to the cluster object that
// requested it. UCP sets it only when it issues a root record, from its own
// configured cluster ID and verified reads; nested records copy their
// parent's. It is never rebound. Owners is the verified owner chain, nearest
// owner first; asserted ownerRefs, annotations and Git URLs are not owners.
type Provenance struct {
	ClusterID string          `json:"clusterId"`
	Namespace NamespaceKey    `json:"namespace"`
	Source    ObjectKey       `json:"source"`
	Owners    []ObjectKey     `json:"owners,omitempty"`
	Snapshot  *SourceSnapshot `json:"snapshot,omitempty"`
	Audit     *SourceAudit    `json:"audit,omitempty"`
}

// SourceRef is the part of a provenance envelope that owned outputs bind to:
// the cluster, the namespace identity and the source object.
type SourceRef struct {
	ClusterID string       `json:"clusterId"`
	Namespace NamespaceKey `json:"namespace"`
	Source    ObjectKey    `json:"source"`
}

// Ref returns p's source reference.
func (p Provenance) Ref() SourceRef {
	return SourceRef{ClusterID: p.ClusterID, Namespace: p.Namespace, Source: p.Source}
}

// Validate checks shape only; it proves nothing about the live cluster.
// Violations return database.ErrInvalid.
func (p Provenance) Validate() error {
	if err := p.Ref().Validate(); err != nil {
		return err
	}
	if len(p.Owners) > MaxOwnerChain {
		return provenance("owner chain is too long")
	}
	seen := map[string]bool{p.Source.UID: true}
	for _, owner := range p.Owners {
		if err := owner.validate(); err != nil {
			return err
		}
		if seen[owner.UID] {
			return provenance("owner chain repeats an object")
		}
		seen[owner.UID] = true
	}
	if s := p.Snapshot; s != nil {
		if s.Generation < 0 || (s.ResourceVersion != "" && !versionPattern.MatchString(s.ResourceVersion)) ||
			(s.SpecDigest != "" && !digestPattern.MatchString(s.SpecDigest)) ||
			(s.Generation == 0 && s.ResourceVersion == "" && s.SpecDigest == "") {
			return provenance("source snapshot is malformed")
		}
	}
	if a := p.Audit; a != nil {
		for _, value := range []string{a.GitURL, a.Revision, a.Path} {
			if !auditText(value) {
				return provenance("source audit metadata is malformed")
			}
		}
	}
	return nil
}

// ValidateNamespace checks the shape of a cluster ID and namespace identity.
func ValidateNamespace(clusterID string, namespace NamespaceKey) error {
	if !clusterIDPattern.MatchString(clusterID) {
		return provenance("cluster ID is malformed")
	}
	if !labelPattern.MatchString(namespace.Name) || !canonicalUUID(namespace.UID) {
		return provenance("namespace identity is malformed")
	}
	return nil
}

// Validate checks a source reference's shape. The source must be namespaced
// in the referenced namespace.
func (r SourceRef) Validate() error {
	if err := ValidateNamespace(r.ClusterID, r.Namespace); err != nil {
		return err
	}
	if err := r.Source.validate(); err != nil {
		return err
	}
	if r.Source.Namespace != r.Namespace.Name {
		return provenance("source object must be in the record's namespace")
	}
	if r.Source.UID == r.Namespace.UID {
		return provenance("source object and namespace must be distinct")
	}
	return nil
}

func (k ObjectKey) validate() error {
	if (k.Group != "" && (len(k.Group) > 253 || !subdomainPattern.MatchString(k.Group))) || !kindPattern.MatchString(k.Kind) ||
		(k.Namespace != "" && !labelPattern.MatchString(k.Namespace)) ||
		len(k.Name) > 253 || !subdomainPattern.MatchString(k.Name) || !canonicalUUID(k.UID) {
		return provenance("object key is malformed")
	}
	return nil
}

func auditText(value string) bool {
	if len(value) > maxAuditLength {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

// CheckSourceBinding enforces which records carry provenance. With a
// configured controller, a record submitted by controller must carry valid
// provenance for clusterID, and every other record must carry none. With no
// controller configured (empty controller), every record with provenance is
// rejected. Violations return database.ErrInvalid.
func CheckSourceBinding(approval Approval, controller, clusterID string) error {
	p := approval.Provenance
	if controller == "" || approval.Submitter != controller {
		if p != nil || approval.DeleteOnly {
			return provenance("only controller records carry provenance")
		}
		return nil
	}
	if p == nil {
		return provenance("controller records require provenance")
	}
	if err := p.Validate(); err != nil {
		return err
	}
	if clusterID == "" || p.ClusterID != clusterID {
		return provenance("record provenance names another cluster")
	}
	return nil
}

// ValidateRootInput checks the stored shape of a record's RootInputHash: when
// set, it must be a canonical input hash on a policy-bound root record, the
// only kind the controller binds a deployment PUT to. Violations return
// database.ErrInvalid.
func ValidateRootInput(a Approval) error {
	if a.RootInputHash == "" {
		return nil
	}
	if !ValidInputHash(a.RootInputHash) || !PolicyBound(a) || a.ParentRecordID != "" {
		return provenance("only a policy-bound root controller record pins a root input")
	}
	return nil
}

// ValidateDirect checks the stored shape of a direct record. Violations
// return database.ErrInvalid.
func ValidateDirect(a Approval) error {
	if !a.Direct {
		return nil
	}
	if len(a.Bounds) != 1 || len(a.Routes) != 1 || a.Routes[0] != a.Bounds[0] ||
		!slices.Equal(a.Actions, []string{a.Bounds[0].Action}) || !slices.Equal(a.Targets, []string{a.Bounds[0].Target}) ||
		a.Application != "" || a.Environment != "" || a.TemplateDigest != "" || a.ExpansionDigest != "" ||
		len(a.PropertyReferences) != 0 || len(a.Bodies) != 0 || a.Recipe != nil || a.ParentRecordID != "" ||
		a.Provenance != nil || a.DeleteOnly || a.NestedDeployment != "" || a.RootInputHash != "" ||
		len(a.KubernetesNamespaces) != 0 || len(a.PlannedAzureEnvironments) != 0 || a.ProviderRequest != nil {
		return &database.ErrInvalid{Message: "execution direct record is malformed"}
	}
	return nil
}

// sameProvenance reports exact equality, including absence.
func sameProvenance(a, b *Provenance) bool { return reflect.DeepEqual(a, b) }

// credentialPlanes maps each cloud credential-use action to the only target
// it is bounded on, the plane whose resources the credential reaches.
var credentialPlanes = map[string]string{
	"system.aws/credentials/use/action":   "/planes/aws/aws",
	"system.azure/credentials/use/action": "/planes/azure/azure",
}

// IsCredentialUse reports whether action is credential use on a cloud plane, a
// catalog permission rather than work on a cloud resource.
func IsCredentialUse(action string) bool {
	_, ok := credentialPlanes[strings.ToLower(action)]
	return ok
}

// ValidateDeleteOnly checks the stored shape of a delete-only record: source
// bound, no recipe, and only delete actions on bounded targets. The one other
// bound is the plane-wide credential use that a delete of a resource on that
// cloud plane needs.
func ValidateDeleteOnly(a Approval) error {
	if !a.DeleteOnly {
		return nil
	}
	if a.Provenance == nil || a.Recipe != nil || len(a.Bounds) == 0 {
		return provenance("delete-only record is malformed")
	}
	for _, action := range a.Actions {
		if _, use := credentialPlanes[strings.ToLower(action)]; !use && !IsDeleteAction(action) {
			return provenance("delete-only record approves a non-delete action")
		}
	}
	for _, bound := range a.Bounds {
		if IsDeleteAction(bound.Action) {
			continue
		}
		plane, use := credentialPlanes[strings.ToLower(bound.Action)]
		if !use || bound.Target != plane || !slices.ContainsFunc(a.Bounds, func(b ActionTarget) bool {
			return IsDeleteAction(b.Action) && strings.HasPrefix(strings.ToLower(b.Target), plane+"/")
		}) {
			return provenance("delete-only record approves a non-delete action")
		}
	}
	return nil
}

// IsDeleteAction reports whether action is a resource delete permission.
func IsDeleteAction(action string) bool {
	return strings.HasSuffix(strings.ToLower(action), "/delete")
}

func provenance(message string) error {
	return &database.ErrInvalid{Message: "execution provenance: " + message}
}
