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

package upgrade

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/radius-project/radius/pkg/upgrade/preflight"
	"github.com/radius-project/radius/pkg/version"
)

var (
	// ErrInvalidVersion means that the installed release or the target release is not a valid version.
	ErrInvalidVersion = errors.New("invalid version")

	// ErrSameVersion means that the installed release and the target release are the same.
	ErrSameVersion = errors.New("target version is the same as the installed version")

	// ErrDowngrade means that the target release is earlier than the installed release.
	ErrDowngrade = errors.New("downgrading is not supported")

	// ErrUnknownSource means that the installed release does not appear in the compatibility contract.
	ErrUnknownSource = errors.New("installed release is not in the compatibility contract")

	// ErrNoRoute means that the contract has no validated route to the target release.
	ErrNoRoute = errors.New("no validated upgrade route")

	// ErrReleaseUnavailable means that a release that a route needs is not published.
	ErrReleaseUnavailable = errors.New("release is not published")
)

// Catalog provides the facts that the planner needs about releases.
type Catalog interface {
	// Contract returns the compatibility contract.
	Contract(ctx context.Context) (*Contract, error)

	// HasRelease reports whether a release is published and can be installed. It returns an
	// error when it cannot tell. It must not report a lookup failure as a missing release.
	HasRelease(ctx context.Context, release string) (bool, error)
}

// InstallationState is what the planner needs to know about the installed Radius.
type InstallationState struct {
	// Release is the installed release, for example "0.62.0".
	Release string
}

// Inspector reads the installed state. Implementations must only read.
type Inspector interface {
	// Inspect returns the installed state.
	Inspect(ctx context.Context) (InstallationState, error)
}

// FixedInspector is an Inspector that returns a state that the caller already read.
type FixedInspector struct {
	State InstallationState
}

// Inspect returns the fixed state.
func (f FixedInspector) Inspect(context.Context) (InstallationState, error) {
	return f.State, nil
}

type staticCatalog struct {
	contract   *Contract
	hasRelease func(ctx context.Context, release string) (bool, error)
}

// NewCatalog returns a Catalog that serves a fixed contract. hasRelease answers release
// availability questions.
func NewCatalog(contract *Contract, hasRelease func(ctx context.Context, release string) (bool, error)) Catalog {
	return &staticCatalog{contract: contract, hasRelease: hasRelease}
}

func (c *staticCatalog) Contract(context.Context) (*Contract, error) {
	return c.contract, nil
}

func (c *staticCatalog) HasRelease(ctx context.Context, release string) (bool, error) {
	if c.hasRelease == nil {
		return false, errors.New("release lookup is not configured")
	}
	return c.hasRelease(ctx, release)
}

// Step is one release-to-release upgrade in a plan.
type Step struct {
	// Source is the release that this step starts from.
	Source string

	// Target is the release that this step installs.
	Target string

	// Bridge is true when this step is not the last step. A bridge installs an intermediate release.
	Bridge bool

	// LiveChecksPending is true when the checks that need the cluster cannot run yet, because they
	// need the previous step to finish first.
	LiveChecksPending bool

	// Transition is the contract entry for this step. It is nil for a step that is not in the contract.
	Transition *Transition
}

// Plan is the planned route from the installed release to the target release.
type Plan struct {
	// Source is the installed release.
	Source string

	// Target is the requested release.
	Target string

	// Steps are the ordered upgrades. A plan always has at least one step.
	Steps []Step

	// Validated is true when every step is in the compatibility contract. It is false for a
	// development build, which is outside the validated routes.
	Validated bool

	// Note explains a plan that is not validated.
	Note string
}

// Planner builds upgrade plans. It only reads state.
type Planner struct {
	catalog   Catalog
	inspector Inspector
}

// NewPlanner returns a Planner.
func NewPlanner(catalog Catalog, inspector Inspector) *Planner {
	return &Planner{catalog: catalog, inspector: inspector}
}

// Plan returns the route from the installed release to target. It never changes the cluster.
// The returned error wraps one of the sentinel errors of this package when the cause is known.
func (p *Planner) Plan(ctx context.Context, target string) (*Plan, error) {
	target = normalizeRelease(target)
	if target == "" || target == "latest" {
		return nil, fmt.Errorf("%w: target %q must be a specific release", ErrInvalidVersion, target)
	}

	state, err := p.inspector.Inspect(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the installed release: %w", err)
	}
	source := normalizeRelease(state.Release)

	if preflight.IsEdgeVersion(source) {
		return planFromEdge(source, target)
	}
	if preflight.IsEdgeVersion(target) {
		return nil, fmt.Errorf("%w: %s is a development build, which no validated route reaches", ErrNoRoute, target)
	}

	sourceVersion, err := parseExactRelease(source)
	if err != nil {
		return nil, fmt.Errorf("%w: installed release: %w", ErrInvalidVersion, err)
	}
	targetVersion, err := parseExactRelease(target)
	if err != nil {
		return nil, fmt.Errorf("%w: target release: %w", ErrInvalidVersion, err)
	}

	switch c := version.Compare(targetVersion, sourceVersion); {
	case c == 0:
		return nil, fmt.Errorf("%w: %s", ErrSameVersion, source)
	case c < 0:
		return nil, fmt.Errorf("%w: %s is earlier than %s", ErrDowngrade, target, source)
	}

	contract, err := p.catalog.Contract(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to read the compatibility contract: %w", err)
	}
	if err := contract.Validate(); err != nil {
		return nil, err
	}
	if !contract.mentions(source) {
		return nil, fmt.Errorf("%w: %s", ErrUnknownSource, source)
	}

	return p.route(ctx, contract, source, target, targetVersion)
}

// planFromEdge handles a development build as the installed release. The legacy rule decides, and
// the plan is not validated.
func planFromEdge(source, target string) (*Plan, error) {
	allowed, message, err := preflight.ValidateVersionJump(source, target)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidVersion, err)
	}
	if !allowed {
		return nil, fmt.Errorf("%w: %s", ErrNoRoute, message)
	}

	return &Plan{
		Source:    source,
		Target:    target,
		Validated: false,
		Note:      "A development build is outside the validated routes. The version rule for a single step applies.",
		Steps:     []Step{{Source: source, Target: target}},
	}, nil
}

// route searches the contract breadth-first, so it finds the route with the fewest steps. It
// explores transitions in ascending target order, so the result is the same on every run.
func (p *Planner) route(ctx context.Context, contract *Contract, source, target string, targetVersion *semver.Version) (*Plan, error) {
	adjacent := make(map[string][]*Transition)
	versions := make(map[string]*semver.Version)
	for i := range contract.Transitions {
		t := &contract.Transitions[i]
		adjacent[t.Source] = append(adjacent[t.Source], t)
		// Validate already parsed these values.
		versions[t.Target], _ = parseExactRelease(t.Target)
	}
	for _, list := range adjacent {
		sort.Slice(list, func(i, j int) bool {
			if c := version.Compare(versions[list[i].Target], versions[list[j].Target]); c != 0 {
				return c < 0
			}
			return list[i].Target < list[j].Target
		})
	}

	published := make(map[string]bool)
	isPublished := func(release string) (bool, error) {
		if ok, found := published[release]; found {
			return ok, nil
		}
		ok, err := p.catalog.HasRelease(ctx, release)
		if err != nil {
			return false, fmt.Errorf("failed to check whether release %s is published: %w", release, err)
		}
		published[release] = ok
		return ok, nil
	}

	var rejected, unpublished []string
	reached := map[string]*Transition{}
	visited := map[string]bool{source: true}
	queue := []string{source}

	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]

		for _, t := range adjacent[node] {
			if visited[t.Target] {
				continue
			}
			next := versions[t.Target]
			if version.Compare(next, targetVersion) > 0 {
				continue
			}
			if t.Target != target && next.Prerelease() != "" && targetVersion.Prerelease() == "" {
				rejected = append(rejected, fmt.Sprintf("%s to %s: a bridge cannot be a prerelease", t.Source, t.Target))
				continue
			}
			allowed, message, err := preflight.ValidateVersionJump(t.Source, t.Target)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrMalformedContract, err)
			}
			if !allowed {
				rejected = append(rejected, fmt.Sprintf("%s to %s: %s", t.Source, t.Target, message))
				continue
			}
			ok, err := isPublished(t.Target)
			if err != nil {
				return nil, err
			}
			if !ok {
				unpublished = append(unpublished, t.Target)
				continue
			}

			visited[t.Target] = true
			reached[t.Target] = t
			if t.Target == target {
				return buildPlan(source, target, reached), nil
			}
			queue = append(queue, t.Target)
		}
	}

	if len(unpublished) > 0 {
		return nil, fmt.Errorf("%w: release %s is needed for a route from %s to %s", ErrReleaseUnavailable, strings.Join(dedupe(unpublished), ", "), source, target)
	}

	detail := fmt.Sprintf("from %s to %s", source, target)
	if len(rejected) > 0 {
		detail += " (excluded: " + strings.Join(rejected, "; ") + ")"
	}
	return nil, fmt.Errorf("%w %s", ErrNoRoute, detail)
}

func buildPlan(source, target string, reached map[string]*Transition) *Plan {
	var steps []Step
	for node := target; node != source; {
		t := reached[node]
		transition := *t
		steps = append(steps, Step{Source: t.Source, Target: t.Target, Transition: &transition})
		node = t.Source
	}
	for i, j := 0, len(steps)-1; i < j; i, j = i+1, j-1 {
		steps[i], steps[j] = steps[j], steps[i]
	}
	for i := range steps {
		steps[i].Bridge = i < len(steps)-1
		steps[i].LiveChecksPending = i > 0
	}

	return &Plan{Source: source, Target: target, Steps: steps, Validated: true}
}

// mentions reports whether a release is the source or the target of any transition.
func (c *Contract) mentions(release string) bool {
	for _, t := range c.Transitions {
		if t.Source == release || t.Target == release {
			return true
		}
	}
	return false
}

func normalizeRelease(release string) string {
	release = strings.TrimSpace(release)
	if strings.HasPrefix(release, "v") {
		return strings.TrimPrefix(release, "v")
	}
	return release
}

func dedupe(values []string) []string {
	seen := make(map[string]bool, len(values))
	var out []string
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
