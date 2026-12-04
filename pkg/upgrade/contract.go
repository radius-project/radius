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

// Package upgrade plans Radius upgrades across releases. It describes which release-to-release
// transitions are allowed (the compatibility contract) and builds a route from the installed
// release to a target release. Planning only reads state. It never changes a cluster.
package upgrade

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/radius-project/radius/pkg/upgrade/preflight"
	"github.com/radius-project/radius/pkg/version"
)

const (
	// ContractSchemaVersion is the schema version that this package reads. A contract with another
	// schema version is rejected.
	ContractSchemaVersion = 1

	// MaxTransitions is the largest number of transitions that a contract can hold. A bigger
	// contract is rejected. The planner never truncates a contract.
	MaxTransitions = 1000
)

// ErrMalformedContract means that a compatibility contract is not valid.
var ErrMalformedContract = errors.New("malformed compatibility contract")

// WriteMode states how a transition treats management writes while it runs.
type WriteMode string

const (
	// WriteModeOnline means that management writes can continue during the transition. Use it only
	// when mixed-version and concurrent-write behavior is proven safe.
	WriteModeOnline WriteMode = "online"

	// WriteModeDrain means that active work must finish and new management writes must stop until
	// the transition is verified. Running application workloads are not affected.
	WriteModeDrain WriteMode = "drain"
)

// EvidenceKind states how strong an evidence entry is.
type EvidenceKind string

const (
	// EvidenceDesignAnalysis is a reviewed written analysis. It is not a test result.
	EvidenceDesignAnalysis EvidenceKind = "design-analysis"

	// EvidenceDevelopmentTest is a test that runs a released source against a build of the target
	// line. It is not release evidence.
	EvidenceDevelopmentTest EvidenceKind = "development-test"

	// EvidenceReleaseTest is a test that runs the exact published source and target artifacts.
	EvidenceReleaseTest EvidenceKind = "release-test"
)

// Evidence points to the analysis or test that supports a transition.
type Evidence struct {
	// Kind states how strong the evidence is.
	Kind EvidenceKind `json:"kind"`

	// Reference is a repository path or URL that describes the evidence.
	Reference string `json:"reference"`
}

// Recovery states what is possible after a transition changed the installation.
type Recovery struct {
	// ForwardOnly is true when the transition changes persisted data in a way that a Helm
	// rollback cannot undo.
	ForwardOnly bool `json:"forwardOnly"`

	// Notes explains the recovery boundary in plain language.
	Notes string `json:"notes,omitempty"`
}

// Transition is one allowed upgrade from an exact source release to an exact target release.
// Only a transition in the contract is allowed. The planner never infers a transition from
// version numbers.
type Transition struct {
	// Source is the exact installed release, for example "0.62.0".
	Source string `json:"source"`

	// Target is the exact release that this transition installs.
	Target string `json:"target"`

	// Reason explains why the transition is allowed, or why it must run as a bridge.
	Reason string `json:"reason"`

	// WriteMode states how management writes are treated during the transition.
	WriteMode WriteMode `json:"writeMode"`

	// Completion names the checks that must pass before the next step. For example, a data
	// migration that the target starts.
	Completion []string `json:"completion,omitempty"`

	// Recovery states the recovery boundary of the transition.
	Recovery Recovery `json:"recovery"`

	// Evidence lists the analysis and tests that support the transition.
	Evidence []Evidence `json:"evidence,omitempty"`
}

// Contract is the set of explicit transitions that Radius allows.
type Contract struct {
	// SchemaVersion is the version of this contract format.
	SchemaVersion int `json:"schemaVersion"`

	// Transitions are the allowed transitions.
	Transitions []Transition `json:"transitions"`
}

// Validate checks that the contract can be used for planning. It returns an error that wraps
// ErrMalformedContract when the contract is not valid.
func (c *Contract) Validate() error {
	if c == nil {
		return fmt.Errorf("%w: contract is missing", ErrMalformedContract)
	}
	if c.SchemaVersion != ContractSchemaVersion {
		return fmt.Errorf("%w: unsupported schema version %d, expected %d", ErrMalformedContract, c.SchemaVersion, ContractSchemaVersion)
	}
	if len(c.Transitions) > MaxTransitions {
		return fmt.Errorf("%w: %d transitions exceed the limit of %d", ErrMalformedContract, len(c.Transitions), MaxTransitions)
	}

	seen := make(map[[2]string]struct{}, len(c.Transitions))
	for i, t := range c.Transitions {
		if err := t.validate(); err != nil {
			return fmt.Errorf("%w: transition %d: %w", ErrMalformedContract, i, err)
		}

		key := [2]string{t.Source, t.Target}
		if _, ok := seen[key]; ok {
			return fmt.Errorf("%w: transition %d: duplicate transition from %s to %s", ErrMalformedContract, i, t.Source, t.Target)
		}
		seen[key] = struct{}{}
	}

	return nil
}

func (t Transition) validate() error {
	source, err := parseExactRelease(t.Source)
	if err != nil {
		return fmt.Errorf("source: %w", err)
	}
	target, err := parseExactRelease(t.Target)
	if err != nil {
		return fmt.Errorf("target: %w", err)
	}
	if version.Compare(target, source) <= 0 {
		return fmt.Errorf("target %s must be later than source %s", t.Target, t.Source)
	}
	if strings.TrimSpace(t.Reason) == "" {
		return errors.New("reason is required")
	}
	if t.WriteMode != WriteModeOnline && t.WriteMode != WriteModeDrain {
		return fmt.Errorf("unknown write mode %q", t.WriteMode)
	}
	for _, check := range t.Completion {
		if strings.TrimSpace(check) == "" {
			return errors.New("completion check name is empty")
		}
	}
	for _, e := range t.Evidence {
		switch e.Kind {
		case EvidenceDesignAnalysis, EvidenceDevelopmentTest, EvidenceReleaseTest:
		default:
			return fmt.Errorf("unknown evidence kind %q", e.Kind)
		}
		if strings.TrimSpace(e.Reference) == "" {
			return errors.New("evidence reference is empty")
		}
	}

	return nil
}

// parseExactRelease parses a release such as "0.62.0" or "0.63.0-rc.1". It rejects the edge
// build, partial versions such as "0.62", and ranges.
func parseExactRelease(release string) (*semver.Version, error) {
	if release != strings.TrimSpace(release) || release == "" {
		return nil, fmt.Errorf("invalid release %q", release)
	}
	if preflight.IsEdgeVersion(release) {
		return nil, fmt.Errorf("release %q is an edge build, which a contract cannot name", release)
	}

	v, err := semver.StrictNewVersion(strings.TrimPrefix(release, "v"))
	if err != nil {
		return nil, fmt.Errorf("invalid release %q: %w", release, err)
	}
	if v.Original() != release {
		return nil, fmt.Errorf("release %q must be written as %q", release, v.Original())
	}

	return v, nil
}
