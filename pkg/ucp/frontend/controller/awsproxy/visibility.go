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

package awsproxy

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"time"

	armrpc_rest "github.com/radius-project/radius/pkg/armrpc/rest"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

const (
	// CreateLookBudget is how long a request that recovers a lost create spends, lookups and pauses together, looking again
	// for a resource AWS may not show yet (see lookUntilShown), before it answers 409. A request has 60 seconds in all,
	// the Kubernetes API server's limit for UCP, and recovery also saves the record, may page through a whole list in
	// a Find, checks the aliases that hold the identifier, and then sends a create, update, or delete call, each of
	// which the SDK may retry. 20 seconds leaves two thirds of the limit for those.
	CreateLookBudget = 20 * time.Second

	// firstLookPause is the pause before the first look again. Each later pause doubles, up to maxLookPause, and each
	// is jittered, so requests that recover at the same time don't look at the same moment.
	firstLookPause = time.Second
	maxLookPause   = 4 * time.Second
)

// lookUntilShown calls look, which looks up a record's first create in AWS and reports whether it found it, until it
// finds it or fails, while AWS may not show the create UCP last sent at sent yet (records.CreateUnseen, from the
// handler's native.Options.CreateVisibility) and the request's CreateLookBudget lasts. It returns whether look found
// the create, and, when it didn't, how much longer AWS may not show it: zero means AWS must show it by now, so the
// caller takes it as never made, and more means the caller keeps the record and answers 409 (see notShownYet).
//
// Every call of one request shares the budget (request.lookSpent), which counts the pauses and the time each lookup
// takes. A lookup that misses is final only when it began after the window passed, so one that began inside the window
// and returned after it is followed by another. A lookup after the first runs with what is left of the budget, and
// one that runs out of it is a miss UCP can't decide, so the caller answers 409.
func lookUntilShown(ctx context.Context, r *request, sent *time.Time, look func(ctx context.Context) (bool, error)) (bool, time.Duration, error) {
	window := r.handler.Options().CreateVisibility
	pause := firstLookPause
	for first := true; ; first = false {
		unseen := records.CreateUnseen(sent, window)
		lookCtx, cancel := ctx, context.CancelFunc(func() {})
		if !first {
			lookCtx, cancel = context.WithTimeout(ctx, CreateLookBudget-r.lookSpent)
		}
		start := time.Now()
		found, err := look(lookCtx)
		cancel()
		r.lookSpent += time.Since(start)
		if err != nil && ctx.Err() == nil && errors.Is(lookCtx.Err(), context.DeadlineExceeded) {
			return false, undecided(sent, window), nil
		}
		if found || err != nil {
			return found, 0, err
		}
		if unseen == 0 {
			return false, 0, nil
		}
		// After the window passes, wait is zero, and the next lookup decides.
		wait := min(jitter(pause), records.CreateUnseen(sent, window))
		if r.lookSpent+wait >= CreateLookBudget {
			return false, undecided(sent, window), nil
		}
		if err := records.Sleep(ctx, wait); err != nil {
			return false, 0, err
		}
		r.lookSpent += wait
		pause = min(pause*2, maxLookPause)
	}
}

// undecided returns how long a caller that couldn't decide whether AWS has a create UCP last sent at sent asks the
// client to wait: the rest of the window, and at least a second, because the window may have passed only after the
// last lookup began.
func undecided(sent *time.Time, window time.Duration) time.Duration {
	return max(records.CreateUnseen(sent, window), time.Second)
}

// jitter returns a random duration from half of d to d.
func jitter(d time.Duration) time.Duration {
	return d/2 + rand.N(d/2+1)
}

// notShownYet returns the 409 for a request that couldn't find the record's first create while AWS may not show it
// yet, unseen. again names what to send again: Deploy or Delete.
func notShownYet(r *request, again string, unseen time.Duration) armrpc_rest.Response {
	seconds := int(math.Ceil(unseen.Seconds()))
	unit := "seconds"
	if seconds == 1 {
		unit = "second"
	}
	return conflict("AWS may not show the AWS resource %q yet, because UCP sent its create moments ago, so UCP can't tell whether the create reached AWS. UCP changed nothing. %s again in %d %s.", r.id.Name(), again, seconds, unit)
}
