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
	"errors"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// CallerAccount returns the account ID of STS's answer to GetCallerIdentity, the account a handler calls AWS as. A
// handler passes the call's results straight in, such as CallerAccount(h.accounts.GetCallerIdentity(...)), so the
// call stays in its own source, where the schema permission tests find it. An answer without an account is an error.
func CallerAccount(out *sts.GetCallerIdentityOutput, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if out == nil || aws.ToString(out.Account) == "" {
		return "", errors.New("AWS STS returned no account for the caller")
	}
	return aws.ToString(out.Account), nil
}
