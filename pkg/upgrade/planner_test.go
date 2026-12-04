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
	"testing"

	"github.com/radius-project/radius/pkg/upgrade/preflight"
	"github.com/stretchr/testify/require"
)

func transition(source, target string) Transition {
	return Transition{Source: source, Target: target, Reason: "test", WriteMode: WriteModeDrain}
}

func contractOf(transitions ...Transition) *Contract {
	return &Contract{SchemaVersion: ContractSchemaVersion, Transitions: transitions}
}

func allPublished(context.Context, string) (bool, error) { return true, nil }

func publishedOnly(releases ...string) func(context.Context, string) (bool, error) {
	set := map[string]bool{}
	for _, r := range releases {
		set[r] = true
	}
	return func(_ context.Context, release string) (bool, error) { return set[release], nil }
}

func plan(t *testing.T, contract *Contract, hasRelease func(context.Context, string) (bool, error), installed, target string) (*Plan, error) {
	t.Helper()
	return NewPlanner(NewCatalog(contract, hasRelease), FixedInspector{State: InstallationState{Release: installed}}).Plan(t.Context(), target)
}

func targets(p *Plan) []string {
	var out []string
	for _, s := range p.Steps {
		out = append(out, s.Target)
	}
	return out
}

func TestPlanner_Plan(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		contract    *Contract
		hasRelease  func(context.Context, string) (bool, error)
		installed   string
		target      string
		wantErr     error
		wantTargets []string
		wantBridges []bool
	}{
		{
			name:        "adjacent path",
			contract:    contractOf(transition("0.62.0", "0.63.0")),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.63.0",
			wantTargets: []string{"0.63.0"},
			wantBridges: []bool{false},
		},
		{
			name:        "v prefix is accepted",
			contract:    contractOf(transition("0.62.0", "0.63.0")),
			hasRelease:  allPublished,
			installed:   "v0.62.0",
			target:      "v0.63.0",
			wantTargets: []string{"0.63.0"},
			wantBridges: []bool{false},
		},
		{
			name: "required bridge",
			contract: contractOf(
				transition("0.62.0", "0.63.0"),
				transition("0.63.0", "0.64.0"),
			),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.64.0",
			wantTargets: []string{"0.63.0", "0.64.0"},
			wantBridges: []bool{true, false},
		},
		{
			name: "direct skip that the step rule rejects is ignored",
			contract: contractOf(
				transition("0.62.0", "0.64.0"),
				transition("0.62.0", "0.63.0"),
				transition("0.63.0", "0.64.0"),
			),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.64.0",
			wantTargets: []string{"0.63.0", "0.64.0"},
			wantBridges: []bool{true, false},
		},
		{
			name: "route does not pass the target",
			contract: contractOf(
				transition("0.62.0", "0.63.0"),
				transition("0.63.0", "0.64.0"),
			),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.63.0",
			wantTargets: []string{"0.63.0"},
			wantBridges: []bool{false},
		},
		{
			name: "patch step then minor step",
			contract: contractOf(
				transition("0.62.0", "0.62.1"),
				transition("0.62.1", "0.63.0"),
			),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.63.0",
			wantTargets: []string{"0.62.1", "0.63.0"},
			wantBridges: []bool{true, false},
		},
		{
			name:       "missing target release",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: publishedOnly(),
			installed:  "0.62.0",
			target:     "0.63.0",
			wantErr:    ErrReleaseUnavailable,
		},
		{
			name: "missing bridge release",
			contract: contractOf(
				transition("0.62.0", "0.63.0"),
				transition("0.63.0", "0.64.0"),
			),
			hasRelease: publishedOnly("0.64.0"),
			installed:  "0.62.0",
			target:     "0.64.0",
			wantErr:    ErrReleaseUnavailable,
		},
		{
			name:       "no route",
			contract:   contractOf(transition("0.62.0", "0.63.0"), transition("0.70.0", "0.71.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.71.0",
			wantErr:    ErrNoRoute,
		},
		{
			name:       "known release without outgoing transition",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.63.0",
			target:     "0.64.0",
			wantErr:    ErrNoRoute,
		},
		{
			name:       "direct skip only is not a route",
			contract:   contractOf(transition("0.62.0", "0.64.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.64.0",
			wantErr:    ErrNoRoute,
		},
		{
			name:       "same version",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.62.0",
			wantErr:    ErrSameVersion,
		},
		{
			name:       "downgrade",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.63.0",
			target:     "0.62.0",
			wantErr:    ErrDowngrade,
		},
		{
			name:       "malformed contract: unsupported schema",
			contract:   &Contract{SchemaVersion: 2},
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.63.0",
			wantErr:    ErrMalformedContract,
		},
		{
			name:       "malformed contract: duplicate transition",
			contract:   contractOf(transition("0.62.0", "0.63.0"), transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.63.0",
			wantErr:    ErrMalformedContract,
		},
		{
			name:       "malformed contract: downgrade transition",
			contract:   contractOf(transition("0.63.0", "0.62.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.63.0",
			wantErr:    ErrMalformedContract,
		},
		{
			name:       "unknown source",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.50.0",
			target:     "0.63.0",
			wantErr:    ErrUnknownSource,
		},
		{
			name:       "invalid installed release",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "not-a-version",
			target:     "0.63.0",
			wantErr:    ErrInvalidVersion,
		},
		{
			name:       "latest is not a specific target",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "latest",
			wantErr:    ErrInvalidVersion,
		},
		{
			name:       "partial target version",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.63",
			wantErr:    ErrInvalidVersion,
		},
		{
			name: "release candidate target",
			contract: contractOf(
				transition("0.62.0", "0.63.0-rc.1"),
				transition("0.63.0-rc.1", "0.63.0"),
			),
			hasRelease:  allPublished,
			installed:   "0.62.0",
			target:      "0.63.0-rc.1",
			wantTargets: []string{"0.63.0-rc.1"},
			wantBridges: []bool{false},
		},
		{
			name: "release candidate is not a bridge to a stable target",
			contract: contractOf(
				transition("0.62.0", "0.63.0-rc.1"),
				transition("0.63.0-rc.1", "0.63.0"),
			),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     "0.63.0",
			wantErr:    ErrNoRoute,
		},
		{
			name:       "edge target from a release",
			contract:   contractOf(transition("0.62.0", "0.63.0")),
			hasRelease: allPublished,
			installed:  "0.62.0",
			target:     preflight.RADIUS_EDGE_APP_VERSION,
			wantErr:    ErrNoRoute,
		},
		{
			name:        "edge source uses the step rule and is not validated",
			contract:    contractOf(),
			hasRelease:  allPublished,
			installed:   preflight.RADIUS_EDGE_APP_VERSION,
			target:      "0.63.0",
			wantTargets: []string{"0.63.0"},
			wantBridges: []bool{false},
		},
		{
			name:       "edge source with invalid target",
			contract:   contractOf(),
			hasRelease: allPublished,
			installed:  preflight.RADIUS_EDGE_CHART_VERSION,
			target:     "nonsense",
			wantErr:    ErrInvalidVersion,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := plan(t, tt.contract, tt.hasRelease, tt.installed, tt.target)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				require.Nil(t, got)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.wantTargets, targets(got))
			for i, step := range got.Steps {
				require.Equal(t, tt.wantBridges[i], step.Bridge, "step %d", i)
				require.Equal(t, i > 0, step.LiveChecksPending, "step %d", i)
			}
			require.Equal(t, !preflight.IsEdgeVersion(tt.installed), got.Validated)
			if got.Validated {
				for _, step := range got.Steps {
					require.NotNil(t, step.Transition)
				}
			}
		})
	}
}

func TestPlanner_Plan_PicksTheShortestRoute(t *testing.T) {
	t.Parallel()

	contract := contractOf(
		transition("0.62.0", "0.62.1"),
		transition("0.62.1", "0.63.0"),
		transition("0.62.0", "0.63.0"),
	)

	for range 10 {
		got, err := plan(t, contract, allPublished, "0.62.0", "0.63.0")
		require.NoError(t, err)
		require.Equal(t, []string{"0.63.0"}, targets(got))
	}
}

func TestPlanner_Plan_ReportsLookupFailures(t *testing.T) {
	t.Parallel()

	lookupErr := errors.New("registry unreachable")
	_, err := plan(t, contractOf(transition("0.62.0", "0.63.0")), func(context.Context, string) (bool, error) {
		return false, lookupErr
	}, "0.62.0", "0.63.0")

	require.ErrorIs(t, err, lookupErr)
	require.NotErrorIs(t, err, ErrReleaseUnavailable)
}

func TestPlanner_Plan_ChecksEachReleaseOnce(t *testing.T) {
	t.Parallel()

	calls := map[string]int{}
	contract := contractOf(
		transition("0.62.0", "0.63.0"),
		transition("0.63.0", "0.64.0"),
		transition("0.62.0", "0.64.0"),
	)
	_, err := plan(t, contract, func(_ context.Context, release string) (bool, error) {
		calls[release]++
		return true, nil
	}, "0.62.0", "0.64.0")

	require.NoError(t, err)
	for release, n := range calls {
		require.Equal(t, 1, n, release)
	}
}

func TestPlanner_Plan_InspectorFailure(t *testing.T) {
	t.Parallel()

	inspectErr := errors.New("cluster unreachable")
	planner := NewPlanner(NewCatalog(contractOf(transition("0.62.0", "0.63.0")), allPublished), failingInspector{inspectErr})

	_, err := planner.Plan(t.Context(), "0.63.0")
	require.ErrorIs(t, err, inspectErr)
}

type failingInspector struct{ err error }

func (f failingInspector) Inspect(context.Context) (InstallationState, error) {
	return InstallationState{}, f.err
}

func TestContract_Validate(t *testing.T) {
	t.Parallel()

	valid := transition("0.62.0", "0.63.0")
	with := func(mutate func(*Transition)) *Contract {
		tr := valid
		mutate(&tr)
		return contractOf(tr)
	}

	tests := []struct {
		name     string
		contract *Contract
		wantErr  bool
	}{
		{"valid", contractOf(valid), false},
		{"empty transitions", contractOf(), false},
		{"nil contract", nil, true},
		{"wrong schema version", &Contract{SchemaVersion: 0}, true},
		{"v prefix in source", with(func(tr *Transition) { tr.Source = "v0.62.0" }), true},
		{"partial source", with(func(tr *Transition) { tr.Source = "0.62" }), true},
		{"empty target", with(func(tr *Transition) { tr.Target = "" }), true},
		{"edge source", with(func(tr *Transition) { tr.Source = "edge" }), true},
		{"edge chart target", with(func(tr *Transition) { tr.Target = preflight.RADIUS_EDGE_CHART_VERSION }), true},
		{"same source and target", with(func(tr *Transition) { tr.Target = "0.62.0" }), true},
		{"missing reason", with(func(tr *Transition) { tr.Reason = " " }), true},
		{"unknown write mode", with(func(tr *Transition) { tr.WriteMode = "fast" }), true},
		{"empty completion name", with(func(tr *Transition) { tr.Completion = []string{""} }), true},
		{"unknown evidence kind", with(func(tr *Transition) { tr.Evidence = []Evidence{{Kind: "hope", Reference: "x"}} }), true},
		{"empty evidence reference", with(func(tr *Transition) { tr.Evidence = []Evidence{{Kind: EvidenceReleaseTest}} }), true},
		{"duplicate transition", contractOf(valid, valid), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.contract.Validate()
			if tt.wantErr {
				require.ErrorIs(t, err, ErrMalformedContract)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestContract_Validate_TooManyTransitions(t *testing.T) {
	t.Parallel()

	c := &Contract{SchemaVersion: ContractSchemaVersion, Transitions: make([]Transition, MaxTransitions+1)}
	require.ErrorIs(t, c.Validate(), ErrMalformedContract)
}

// The planner and the pre-upgrade validation must agree: every transition in the shipped contract,
// and every step that the planner plans, passes the same rule that the cluster hook runs.
func TestInitialContract(t *testing.T) {
	t.Parallel()

	contract := InitialContract()
	require.NoError(t, contract.Validate())

	for _, tr := range contract.Transitions {
		ok, message, err := preflight.ValidateVersionJump(tr.Source, tr.Target)
		require.NoError(t, err)
		require.True(t, ok, "%s to %s: %s", tr.Source, tr.Target, message)

		ok, _, err = preflight.NewVersionCompatibilityCheck(tr.Source, tr.Target).Run(t.Context())
		require.NoError(t, err)
		require.True(t, ok)
	}

	got, err := plan(t, contract, allPublished, "0.62.0", "0.63.0")
	require.NoError(t, err)
	require.Equal(t, []string{"0.63.0"}, targets(got))
	require.Equal(t, []string{"sha256-migration"}, got.Steps[0].Transition.Completion)
}
