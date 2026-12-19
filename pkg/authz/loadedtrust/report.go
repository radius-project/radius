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

// Package loadedtrust defines the loaded-trust contract: what each Radius internal
// component reports about the trust anchors its process has loaded now, how UCP
// authenticates and stores those reports, and how an operator with pods/portforward
// observes them. Later layers (CA rotation, certificate-mode and TLS-provider
// transitions) decide phases from this evidence; this package advances nothing.
package loadedtrust

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	// SchemaVersion is the loaded-trust report schema.
	SchemaVersion = 3
	// MaxReportBytes bounds one encoded report.
	MaxReportBytes = 8 << 10
	// AuthorityInternalComponent names the outbound internal component authority.
	AuthorityInternalComponent = "internal-component"
	// maxCAs matches the Radius trust bundle bound.
	maxCAs = 16
)

// Component names of loaded-trust producers. Each is also its ServiceAccount.
const (
	ComponentUCP            = "ucp"
	ComponentApplicationsRP = "applications-rp"
	ComponentDynamicRP      = "dynamic-rp"
	ComponentController     = "controller"
	// ComponentEngine is the deployment engine. Its producer lives in the
	// radius-project/deployment-engine repository; without it the engine is missing.
	ComponentEngine = "bicep-de"
)

// ucpReceivers are the components UCP calls with its outbound internal authority.
var ucpReceivers = []string{ComponentApplicationsRP, ComponentEngine, ComponentDynamicRP}

// reportingCallers are the components that push reports to UCP.
var reportingCallers = []string{ComponentApplicationsRP, ComponentEngine, ComponentController, ComponentDynamicRP}

// Report is what one process states about the trust anchors it has loaded now.
// It never carries certificates, keys or tokens.
type Report struct {
	SchemaVersion int               `json:"schemaVersion"`
	Component     string            `json:"component"`
	Namespace     string            `json:"namespace"`
	PodUID        string            `json:"podUid"`
	BootID        string            `json:"bootId"`
	Sequence      uint64            `json:"sequence"`
	InitializedAt time.Time         `json:"initializedAt"`
	Provider      authz.TLSProvider `json:"provider"`
	Mode          authz.Mode        `json:"mode"`
	Authorities   []Authority       `json:"authorities"`
}

// Authority is one outbound authority and the anchors it verifies receivers with.
// With the external provider it has no Radius anchors, so only Name is set.
type Authority struct {
	Name string `json:"name"`
	// Receivers are the SPIFFE IDs this authority requires of the servers it calls.
	Receivers         []string   `json:"receivers,omitempty"`
	TrustBundleSHA256 string     `json:"trustBundleSha256,omitempty"`
	CASHA256          []string   `json:"caSha256,omitempty"`
	NotBefore         *time.Time `json:"notBefore,omitempty"`
	NotAfter          *time.Time `json:"notAfter,omitempty"`
	// Generation is the trust Source's reload generation; it orders changes within a boot.
	Generation uint64 `json:"generation,omitempty"`
}

// ExpectedReceivers returns the sorted SPIFFE IDs component's authority must require.
func ExpectedReceivers(component, trustDomain, namespace string) ([]string, error) {
	if trustDomain == "" {
		trustDomain = mtls.DefaultTrustDomain
	}
	var names []string
	switch {
	case component == ComponentUCP:
		names = ucpReceivers
	case slices.Contains(reportingCallers, component):
		names = []string{ComponentUCP}
	default:
		return nil, fmt.Errorf("unknown loaded-trust component %q", component)
	}
	receivers := make([]string, 0, len(names))
	for _, name := range names {
		receivers = append(receivers, mtls.SPIFFEID(trustDomain, namespace, name))
	}
	slices.Sort(receivers)
	return receivers, nil
}

// Validate checks the report's shape. It does not check who sent it; the receiver
// binds the pod, component and TLS state.
func (r Report) Validate() error {
	fail := func(reason string) error { return fmt.Errorf("invalid loaded-trust report: %s", reason) }
	switch {
	case r.SchemaVersion != SchemaVersion:
		return fail("unsupported schemaVersion")
	case r.Component != ComponentUCP && !slices.Contains(reportingCallers, r.Component):
		return fail("unknown component")
	case len(validation.IsDNS1123Label(r.Namespace)) != 0:
		return fail("invalid namespace")
	case !mtls.ValidUUID(r.PodUID) || !mtls.ValidUUID(r.BootID):
		return fail("podUid and bootId must be canonical UUIDs")
	case r.Sequence == 0:
		return fail("sequence must be positive")
	case r.InitializedAt.IsZero() || r.InitializedAt.Location() != time.UTC:
		return fail("initializedAt must be UTC")
	case r.Mode != authz.ModeDryRun && r.Mode != authz.ModeEnforce:
		return fail("mode must be dryRun or enforce")
	case len(r.Authorities) != 1 || r.Authorities[0].Name != AuthorityInternalComponent:
		return fail("exactly one internal-component authority is required")
	}
	a := r.Authorities[0]
	switch r.Provider {
	case authz.TLSProviderExternal:
		if len(a.Receivers) != 0 || a.TrustBundleSHA256 != "" || len(a.CASHA256) != 0 ||
			a.NotBefore != nil || a.NotAfter != nil || a.Generation != 0 {
			return fail("external provider reports carry no Radius trust")
		}
		return nil
	case authz.TLSProviderRadius:
	default:
		return fail("provider must be radius or external")
	}
	switch {
	case len(a.Receivers) == 0 || !sortedUnique(a.Receivers):
		return fail("receivers must be sorted, unique and non-empty")
	case !mtls.ValidFingerprint(a.TrustBundleSHA256):
		return fail("invalid trustBundleSha256")
	case len(a.CASHA256) == 0 || len(a.CASHA256) > maxCAs || !sortedUnique(a.CASHA256):
		return fail("caSha256 must hold 1-16 sorted, unique fingerprints")
	case a.NotBefore == nil || a.NotAfter == nil || !a.NotBefore.Before(*a.NotAfter) ||
		a.NotBefore.Location() != time.UTC || a.NotAfter.Location() != time.UTC:
		return fail("notBefore and notAfter must be ordered UTC times")
	case a.Generation == 0:
		return fail("generation must be positive")
	}
	for _, ca := range a.CASHA256 {
		if !mtls.ValidFingerprint(ca) {
			return fail("invalid caSha256 entry")
		}
	}
	for _, receiver := range a.Receivers {
		if len(receiver) > 512 || !strings.HasPrefix(receiver, "spiffe://") {
			return fail("receivers must be SPIFFE IDs")
		}
	}
	return nil
}

// Encode returns the report's canonical JSON.
func (r Report) Encode() ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxReportBytes {
		return nil, errors.New("loaded-trust report exceeds its size bound")
	}
	return data, nil
}

// DecodeReport strictly decodes one report: unknown, duplicate or null fields,
// trailing data and oversize input are rejected.
func DecodeReport(data []byte) (Report, error) {
	if len(data) > MaxReportBytes {
		return Report{}, errors.New("invalid loaded-trust report: input exceeds its size bound")
	}
	check := json.NewDecoder(bytes.NewReader(data))
	if err := rejectDuplicatesAndNulls(check); err != nil {
		return Report{}, fmt.Errorf("invalid loaded-trust report: %w", err)
	}
	if _, err := check.Token(); err != io.EOF {
		return Report{}, errors.New("invalid loaded-trust report: trailing data")
	}
	var report Report
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return Report{}, fmt.Errorf("invalid loaded-trust report: %w", err)
	}
	return report, report.Validate()
}

// rejectDuplicatesAndNulls walks one JSON value. encoding/json keeps the last of
// duplicate keys, matches keys case-insensitively and treats null as absent, any of
// which could hide a field, so keys that differ only by case are duplicates too.
func rejectDuplicatesAndNulls(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch token {
	case nil:
		return errors.New("null value")
	case json.Delim('{'):
		var seen []string
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if slices.ContainsFunc(seen, func(other string) bool { return strings.EqualFold(other, name) }) {
				return fmt.Errorf("duplicate field %q", name)
			}
			seen = append(seen, name)
			if err := rejectDuplicatesAndNulls(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case json.Delim('['):
		for decoder.More() {
			if err := rejectDuplicatesAndNulls(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	return nil
}

func sortedUnique(values []string) bool {
	// A sorted slice has no duplicates exactly when compacting it removes nothing.
	return slices.IsSorted(values) && len(slices.Compact(slices.Clone(values))) == len(values)
}
