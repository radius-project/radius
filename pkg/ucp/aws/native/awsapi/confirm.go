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

package awsapi

import (
	"context"
	"fmt"
	"time"

	"github.com/radius-project/radius/pkg/ucp/aws/native"
)

// Pause waits for d, or until ctx ends. A handler keeps one, set to Sleep, so its tests can replace it and not wait.
type Pause func(ctx context.Context, d time.Duration)

// Sleep waits for d, or until ctx ends.
func Sleep(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Confirm reads until shown reports that a read shows a change AWS accepted, so the next read sees it, for up to reads
// reads, with wait pausing for every between them. AWS accepted the change, but until a read shows it, a later deploy
// could read the earlier value and keep, or send again, a value the template removed. So when no read shows it,
// Confirm returns a failure whose outcome is unknown, which keeps the template's values as possibly applied: the next
// deploy sends the template's value at each of them. The failure is throttled when AWS throttled the last read. what
// names the resource, such as `the policy "a|b"`.
func Confirm(ctx context.Context, wait Pause, reads int, every time.Duration, what string, read func(context.Context) (map[string]any, error), shown func(map[string]any) bool) error {
	var err error
	for i := range reads {
		if i > 0 {
			wait(ctx, every)
		}
		// Both cases of a pause's select can be ready at once, so ctx is checked before every read.
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		var got map[string]any
		if got, err = read(ctx); err == nil && shown(got) {
			return nil
		}
	}
	message := fmt.Sprintf("AWS accepted the change to %s, but no read showed it within %s, so UCP can't tell what AWS has. Deploy again.", what, time.Duration(reads)*every)
	if err != nil {
		message += " The last read failed: " + err.Error()
	}
	return &native.Failure{Message: message, Throttled: Throttled(err), Outcome: native.OutcomeUnknown}
}
