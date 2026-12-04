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

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/radius-project/radius/pkg/upgrade"
	"github.com/radius-project/radius/pkg/upgrade/preflight"
)

// planUpgrade builds the upgrade route for --preflight-only. It only reads: it asks the chart repository which
// releases are published and changes nothing in the cluster. It returns a nil plan when the installed release is
// not in the inventory.
func (r *Runner) planUpgrade(ctx context.Context, currentVersion, targetVersion string) (*upgrade.Plan, error) {
	localTarget := strings.TrimPrefix(targetVersion, "v")
	contract := r.contract
	if contract == nil {
		contract = upgrade.InitialContract()
	}
	catalog := upgrade.NewCatalog(contract, func(ctx context.Context, release string) (bool, error) {
		// A chart from --chart supplies the target. Releases that the route passes through come from the repository.
		if r.Chart != "" && release == localTarget {
			return true, nil
		}
		return r.Helm.RadiusChartAvailable(ctx, release)
	})
	inspector := upgrade.FixedInspector{State: upgrade.InstallationState{Release: currentVersion}}

	plan, err := upgrade.NewPlanner(catalog, inspector).Plan(ctx, targetVersion)
	if errors.Is(err, upgrade.ErrUnknownSource) || errors.Is(err, upgrade.ErrNoRoute) {
		// The upgrade command still uses the single-step rule for releases that the inventory does not cover.
		// Preflight must give the same answer as the upgrade, so it does the same.
		if ok, _, jumpErr := preflight.ValidateVersionJump(currentVersion, targetVersion); jumpErr == nil && ok {
			r.Output.LogInfo("No validated route is in the upgrade compatibility inventory for %s to %s. Only the single-step version check applies.", currentVersion, targetVersion)
			return nil, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("no validated upgrade route: %w", err)
	}
	if len(plan.Steps) > 1 && r.Chart != "" {
		return nil, errors.New("the route has more than one step, so --chart cannot be used. Remove --chart, or upgrade to the first release of the route")
	}

	return plan, nil
}

// logPlan tells the user the planned route and what is still unchecked.
func (r *Runner) logPlan(plan *upgrade.Plan) {
	releases := []string{plan.Source}
	for _, step := range plan.Steps {
		releases = append(releases, step.Target)
	}
	r.Output.LogInfo("Upgrade route: %s (%d step(s))", strings.Join(releases, " -> "), len(plan.Steps))

	if !plan.Validated {
		r.Output.LogInfo("The route is not validated. %s", plan.Note)
		return
	}

	for i, step := range plan.Steps {
		kind := "final step"
		if step.Bridge {
			kind = "bridge"
		}
		r.Output.LogInfo("  Step %d: %s to %s (%s)", i+1, step.Source, step.Target, kind)
		r.Output.LogInfo("    Reason: %s", step.Transition.Reason)
		r.Output.LogInfo("    Management writes during the step: %s", step.Transition.WriteMode)
		if len(step.Transition.Completion) > 0 {
			r.Output.LogInfo("    Completion checks: %s", strings.Join(step.Transition.Completion, ", "))
		}
		if step.Transition.Recovery.ForwardOnly {
			r.Output.LogInfo("    Recovery: forward only. %s", step.Transition.Recovery.Notes)
		} else if step.Transition.Recovery.Notes != "" {
			r.Output.LogInfo("    Recovery: %s", step.Transition.Recovery.Notes)
		}
		if step.LiveChecksPending {
			r.Output.LogInfo("    Cluster checks: pending until %s is installed", step.Source)
		}
	}
	if len(plan.Steps) > 1 {
		r.Output.LogInfo("Cluster checks below run for step 1 only (%s to %s).", plan.Steps[0].Source, plan.Steps[0].Target)
	}
}
