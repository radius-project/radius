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

package chimevoice

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/chimesdkvoice"
	"github.com/aws/aws-sdk-go-v2/service/chimesdkvoice/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	ucp_aws "github.com/radius-project/radius/pkg/ucp/aws"
	"github.com/radius-project/radius/pkg/ucp/aws/native"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/cloudresource"
)

const (
	credentialsType = "AWS::Chime::VoiceConnectorTerminationCredentials"

	voiceConnectorIDProperty = "VoiceConnectorId"
	credentialsProperty      = "Credentials"
	usernameField            = "Username"
	passwordField            = "Password"
)

var (
	_ native.Handler           = (*TerminationCredentials)(nil)
	_ native.IdentifierEncoder = (*TerminationCredentials)(nil)
	_ native.ScopedReader      = (*TerminationCredentials)(nil)
	_ native.ScopedDeleter     = (*TerminationCredentials)(nil)
	_ native.Validator         = (*TerminationCredentials)(nil)
)

// TerminationCredentials serves AWS::Chime::VoiceConnectorTerminationCredentials: the SIP credentials in Credentials,
// as some of the credentials of the Voice Connector VoiceConnectorId. Others can add credentials to the same Voice
// Connector, so the handler reads, changes, and deletes only the usernames the template lists, and leaves the others.
// Its identifier is VoiceConnectorId and a name UCP generates from the record's client token, joined with "|", so
// several templates can add credentials to one Voice Connector.
//
// A Put adds the usernames it doesn't have and sets the password of those it has, so UCP finds a lost create by
// sending it again. AWS lists only usernames, never passwords, and usernames that differ only by case are different
// credentials. Passwords are write-only, and the handler keeps them out of every error it returns. UCP fingerprints
// the whole Credentials array, so a deploy that changes any credential sends every password the template sets, and a
// deploy that changes none sends none.
type TerminationCredentials struct {
	api  API
	wait awsapi.Pause
}

// NewTerminationCredentials returns the handler for the SIP credentials of a Voice Connector.
func NewTerminationCredentials(api API) *TerminationCredentials {
	return &TerminationCredentials{api: api, wait: awsapi.Sleep}
}

// TypeName returns AWS::Chime::VoiceConnectorTerminationCredentials.
func (h *TerminationCredentials) TypeName() string {
	return credentialsType
}

// Options returns how UCP uses the handler.
func (h *TerminationCredentials) Options() native.Options {
	return native.Options{
		List:             native.ListNone,
		Recovery:         native.RecoverByResend,
		Members:          &native.Members{Parent: voiceConnectorIDProperty, List: credentialsProperty, Key: usernameField},
		CreateVisibility: createVisibility,
	}
}

// credential is a username and the password a template sets for it.
type credential struct {
	username string
	password string
}

// voiceConnectorOf returns the Voice Connector ID in identifier. An identifier without one, such as one another
// handler assigned, takes VoiceConnectorId from the first of properties that sets it.
func voiceConnectorOf(identifier string, properties ...map[string]any) (string, error) {
	if vc, _, ok := strings.Cut(identifier, "|"); ok && vc != "" {
		return vc, nil
	}
	for _, p := range properties {
		if vc := awsapi.String(p, voiceConnectorIDProperty); vc != "" {
			return vc, nil
		}
	}
	return "", rejected("the identifier %q of the AWS type %s names no Voice Connector", identifier, credentialsType)
}

// usernamesOf returns the usernames the property sets list, once each.
func usernamesOf(sets ...map[string]any) []string {
	out := []string{}
	for _, p := range sets {
		list, _ := p[credentialsProperty].([]any)
		for _, item := range list {
			object, _ := item.(map[string]any)
			if name, _ := object[usernameField].(string); name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// template returns the Voice Connector ID and the credentials of properties, with a password only for those that set
// one. It returns a client failure for properties AWS would reject or Radius can't track: no credentials, a
// credential without a username, or a username listed twice, which a Put takes once with either password.
func template(properties map[string]any) (string, []credential, error) {
	vc := awsapi.String(properties, voiceConnectorIDProperty)
	if !voiceConnectorIDPattern.MatchString(vc) {
		return "", nil, rejected("set %s to the ID of a Voice Connector: 21 or 22 lowercase letters and digits, or a UUID", voiceConnectorIDProperty)
	}
	credentials, err := credentialsOf(properties)
	if err != nil {
		return "", nil, err
	}
	return vc, credentials, nil
}

// credentialsOf returns the credentials of properties, as template does, without checking VoiceConnectorId.
func credentialsOf(properties map[string]any) ([]credential, error) {
	list, _ := properties[credentialsProperty].([]any)
	if len(list) == 0 {
		return nil, rejected("set at least one credential in %s", credentialsProperty)
	}
	out := []credential{}
	for i, item := range list {
		object, _ := item.(map[string]any)
		username, _ := object[usernameField].(string)
		password, _ := object[passwordField].(string)
		if username == "" {
			return nil, rejected("set %s of item %d of %s", usernameField, i, credentialsProperty)
		}
		if slices.ContainsFunc(out, func(c credential) bool { return c.username == username }) {
			return nil, rejected("item %d of %s has the %s of an earlier item. List each username once", i, credentialsProperty, usernameField)
		}
		out = append(out, credential{username: username, password: password})
	}
	return out, nil
}

// withPasswords returns the Voice Connector ID and the credentials of a template, as template does, and a client
// failure when a credential sets no password.
func withPasswords(properties map[string]any) (string, []credential, error) {
	vc, credentials, err := template(properties)
	if err != nil {
		return "", nil, err
	}
	if err := requirePasswords(credentials); err != nil {
		return "", nil, err
	}
	return vc, credentials, nil
}

// requirePasswords returns a client failure when a credential sets no password.
func requirePasswords(credentials []credential) error {
	if i := slices.IndexFunc(credentials, func(c credential) bool { return c.password == "" }); i >= 0 {
		return rejected("set %s of item %d of %s", passwordField, i, credentialsProperty)
	}
	return nil
}

// Identifier returns Id when the properties set it, as for `existing`, and "" otherwise, because the identifier holds
// a name UCP generates from the record's client token. UCP calls it with a template before any AWS call, so properties
// that set credentials AWS would reject or Radius can't track are rejected here, even with Id.
func (h *TerminationCredentials) Identifier(properties map[string]any) (string, error) {
	id := awsapi.String(properties, "Id")
	if _, ok := properties[credentialsProperty]; ok || id == "" {
		if _, _, err := withPasswords(properties); err != nil {
			return "", err
		}
	}
	return id, nil
}

// Validate rejects a template whose credentials AWS would reject or Radius can't track, such as one that leaves out
// a password or lists a username twice. A template always sets every password, because UCP never stores them, so
// without this, a deploy that sends a lost create again could save the template's usernames before Create rejects it.
// A PUT can name the Voice Connector in its name instead of VoiceConnectorId, so Validate doesn't check it.
func (h *TerminationCredentials) Validate(properties map[string]any) error {
	credentials, err := credentialsOf(properties)
	if err != nil {
		return err
	}
	return requirePasswords(credentials)
}

// usernames returns the usernames of the Voice Connector's credentials, or ErrNotFound when AWS has no such Voice
// Connector.
func (h *TerminationCredentials) usernames(ctx context.Context, region string, vc string) ([]string, error) {
	out, err := h.api.ListVoiceConnectorTerminationCredentials(ctx, &chimesdkvoice.ListVoiceConnectorTerminationCredentialsInput{VoiceConnectorId: aws.String(vc)}, inRegion(region))
	if err != nil {
		return nil, awsapi.NotFound(err, notFoundCode)
	}
	return out.Usernames, nil
}

// settle lists the Voice Connector's usernames until shown reports that a list shows a change AWS accepted, for up to
// confirmReads lists. A Voice Connector AWS no longer has lists no usernames. Until a list shows the change, a later
// deploy could read the earlier usernames and keep one the template removed, or a delete could miss one. So when no
// list shows it, settle returns a failure whose outcome is unknown, which keeps the template's values as possibly
// applied, and the next deploy or delete sends the change again.
func (h *TerminationCredentials) settle(ctx context.Context, region string, vc string, shown func(present []string) bool) error {
	var err error
	for i := range confirmReads {
		if i > 0 {
			h.wait(ctx, confirmPause)
		}
		if ctx.Err() != nil {
			err = ctx.Err()
			break
		}
		var present []string
		present, err = h.usernames(ctx, region, vc)
		if errors.Is(err, native.ErrNotFound) {
			present, err = nil, nil
		}
		if err == nil && shown(present) {
			return nil
		}
	}
	message := fmt.Sprintf("AWS accepted the change to the credentials of Voice Connector %q, but no list showed it within %s, so UCP can't tell what AWS has. Deploy again.", vc, confirmReads*confirmPause)
	if err != nil {
		message += " The last list failed: " + err.Error()
	}
	return &native.Failure{Message: message, Throttled: awsapi.Throttled(err), Outcome: native.OutcomeUnknown}
}

// Read returns every credential of the Voice Connector.
func (h *TerminationCredentials) Read(ctx context.Context, scope cloudresource.Scope, identifier string) (map[string]any, error) {
	return h.ReadScoped(ctx, scope, identifier, nil)
}

// ReadScoped returns the credentials of the Voice Connector whose usernames managed lists, or every credential when
// managed is nil, each with its username only. It returns ErrNotFound when AWS has no such Voice Connector, or it has
// no credentials and managed lists no username. A Voice Connector that has none of the usernames managed lists is
// returned with no credentials.
func (h *TerminationCredentials) ReadScoped(ctx context.Context, scope cloudresource.Scope, identifier string, managed []map[string]any) (map[string]any, error) {
	region := native.Region(scope)
	vc, err := voiceConnectorOf(identifier, managed...)
	if err != nil {
		return nil, err
	}
	present, err := h.usernames(ctx, region, vc)
	if err != nil {
		return nil, err
	}
	listed := usernamesOf(managed...)
	list := []any{}
	for _, name := range present {
		if managed == nil || slices.Contains(listed, name) {
			list = append(list, map[string]any{usernameField: name})
		}
	}
	// A list can miss a username a Put just added, so a Voice Connector that lists none of the usernames the alias may
	// have applied still answers, and a deploy updates it, removing the usernames the alias owns that the template omits,
	// rather than creating it again, which would never remove them.
	if len(list) == 0 && len(listed) == 0 {
		return nil, native.ErrNotFound
	}
	return map[string]any{"Id": identifier, voiceConnectorIDProperty: vc, credentialsProperty: list}, nil
}

// put sets the credentials on the Voice Connector, in one call, and waits until a list shows their usernames. AWS
// applied none of the Put when the error is a native.Failure whose outcome is rejected.
func (h *TerminationCredentials) put(ctx context.Context, region string, vc string, credentials []credential) error {
	input := &chimesdkvoice.PutVoiceConnectorTerminationCredentialsInput{VoiceConnectorId: aws.String(vc)}
	for _, c := range credentials {
		input.Credentials = append(input.Credentials, types.Credential{Username: aws.String(c.username), Password: aws.String(c.password)})
	}
	if _, err := h.api.PutVoiceConnectorTerminationCredentials(ctx, input, inRegion(region)); err != nil {
		return withoutPasswords(err, credentials)
	}
	return h.settle(ctx, region, vc, func(present []string) bool {
		return !slices.ContainsFunc(credentials, func(c credential) bool { return !slices.Contains(present, c.username) })
	})
}

// withoutPasswords returns err, from a Put of credentials, as a failure whose message has none of their passwords,
// because AWS's message can repeat a value it was sent, and UCP shows and logs the message. AWS's API reference doesn't
// say a Put that fails applies none of its credentials, so the outcome is unknown, and UCP keeps the record. The
// exceptions are a Voice Connector AWS doesn't have, which can hold no credentials, a call AWS didn't authorize and
// the SDK didn't retry, and a throttle, which AWS answers before it acts on the Put, so its outcome follows the
// attempts (see awsapi.Rejected): rejected when AWS throttled every attempt, and unknown when an earlier attempt failed
// with a 5xx and may have reached AWS. A throttled Put answers 429, as any throttle does.
func withoutPasswords(err error, credentials []credential) error {
	failure := &native.Failure{Message: redact(err.Error(), credentials), ClientError: ucp_aws.IsClientFault(err), Outcome: native.OutcomeUnknown}
	var answered *native.Failure
	if errors.As(awsapi.Rejected(err), &answered) {
		if answered.Throttled {
			return &native.Failure{Message: redact(answered.Message, credentials), Throttled: true, Outcome: answered.Outcome}
		}
		failure.ClientError = answered.ClientError
	}
	if awsapi.HasCode(err, notFoundCode) || denied(err) && !awsapi.Retried(err) {
		failure.Outcome = native.OutcomeRejected
	}
	return failure
}

// denied reports whether AWS answered the call that failed with err with 401 or 403, which it does when it doesn't
// authorize the call, before it acts on it.
func denied(err error) bool {
	var response *smithyhttp.ResponseError
	if !errors.As(err, &response) {
		return false
	}
	status := response.HTTPStatusCode()
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// redact returns message with "***" in place of each part that is one of the credentials' passwords. It finds every
// part in the original message before it replaces any, so a password that contains or overlaps another is hidden
// whole.
func redact(message string, credentials []credential) string {
	hidden := make([]bool, len(message))
	for _, c := range credentials {
		if c.password == "" {
			continue
		}
		for start := 0; start < len(message); start++ {
			at := strings.Index(message[start:], c.password)
			if at < 0 {
				break
			}
			start += at
			for i := start; i < start+len(c.password); i++ {
				hidden[i] = true
			}
		}
	}
	var out strings.Builder
	for i := 0; i < len(message); {
		if !hidden[i] {
			out.WriteByte(message[i])
			i++
			continue
		}
		out.WriteString("***")
		for i < len(message) && hidden[i] {
			i++
		}
	}
	return out.String()
}

// remove deletes the credentials with the usernames from the Voice Connector, in one call, and waits until a list no
// longer shows them. AWS deletes a username the Voice Connector doesn't have without an error. It returns the delete
// call's error as the SDK returns it, and settle's native.Failure when AWS accepted the delete.
func (h *TerminationCredentials) remove(ctx context.Context, region string, vc string, names []string) error {
	if err := h.deleteCall(ctx, region, vc, names); err != nil {
		return err
	}
	return h.settleRemoved(ctx, region, vc, names)
}

// deleteCall deletes the credentials with the usernames from the Voice Connector, in one call, without waiting.
func (h *TerminationCredentials) deleteCall(ctx context.Context, region string, vc string, names []string) error {
	_, err := h.api.DeleteVoiceConnectorTerminationCredentials(ctx, &chimesdkvoice.DeleteVoiceConnectorTerminationCredentialsInput{
		VoiceConnectorId: aws.String(vc),
		Usernames:        names,
	}, inRegion(region))
	return err
}

// settleRemoved waits until a list no longer shows the usernames, as settle does.
func (h *TerminationCredentials) settleRemoved(ctx context.Context, region string, vc string, names []string) error {
	return h.settle(ctx, region, vc, func(present []string) bool {
		return !slices.ContainsFunc(names, func(name string) bool { return slices.Contains(present, name) })
	})
}

// Create sets the template's credentials on the Voice Connector and returns the identifier. AWS rejects the Put when
// the Voice Connector has no termination settings, or would then have more than 10 credentials. Unless AWS has no
// such Voice Connector, a failed Put may have applied some credentials, so Create returns the identifier with it. The
// alias owns the usernames it owned (request.Owned), and, unless AWS rejected the Put, those the Put adds that the read
// before the create (request.Current) didn't list (see awsapi.ChangeMembers). Setting the password of a username AWS
// already lists, such as one added outside Radius, doesn't make it the alias's.
//
// Before a delete, UCP sends a lost create again without write-only values, so with no passwords. The identifier
// depends only on the client token, so Create then returns it without a call, and the delete removes the usernames the
// Voice Connector has. A template always sets every password, because Identifier rejects one that doesn't.
func (h *TerminationCredentials) Create(ctx context.Context, request native.CreateRequest) (string, error) {
	vc, credentials, err := template(request.Properties)
	if err != nil {
		return "", err
	}
	identifier := vc + "|" + native.GenerateName(request.ClientToken)
	if !slices.ContainsFunc(credentials, func(c credential) bool { return c.password != "" }) {
		return identifier, nil
	}
	if _, credentials, err = withPasswords(request.Properties); err != nil {
		return "", err
	}
	current := usernamesOf(request.Current)
	added := []string{}
	for _, c := range credentials {
		if !slices.Contains(current, c.username) {
			added = append(added, c.username)
		}
	}
	put := awsapi.MemberCall{Adds: usernameItems(added), Call: func() error { return h.put(ctx, request.Region(), vc, credentials) }}
	if err := awsapi.ChangeMembers(h.Options().Members, request.Owned, request.Checkpoint, vc, put); err != nil {
		// AWS may have applied a Put it didn't reject, so UCP keeps the identifier, and a delete removes the usernames.
		var failure *native.Failure
		if errors.As(err, &failure) && failure.Outcome != native.OutcomeRejected {
			return identifier, err
		}
		return "", err
	}
	return identifier, nil
}

// Update deletes the usernames the template no longer lists, that AWS lists or the alias owns, then sets the
// credentials AWS doesn't list and those whose password UCP sends. Deleting a username AWS no longer has succeeds. When a call fails, the alias owns the
// usernames it owned, without those AWS answered a delete of with success, even when no list shows it yet, and with
// the usernames the Put adds that AWS didn't list, unless AWS rejected the Put (see awsapi.ChangeMembers). Setting the password of a username AWS already lists,
// such as one added outside Radius, doesn't make it the alias's.
func (h *TerminationCredentials) Update(ctx context.Context, request native.UpdateRequest) error {
	vc, err := voiceConnectorOf(request.Identifier, request.Desired, request.Current)
	if err != nil {
		return err
	}
	_, desired, err := withPasswords(request.Desired)
	if err != nil {
		return err
	}
	target, err := awsapi.Patched(request, "the credentials")
	if err != nil {
		return err
	}
	current := usernamesOf(request.Current)
	sent := sentPasswords(target)
	calls := []awsapi.MemberCall{}
	// A list can miss a username a Put just added, such as one a failed update may have added, so the delete also
	// takes the usernames the alias owns that the template no longer lists, as DeleteScoped does. AWS deletes a username
	// it doesn't have without an error.
	removed := slices.DeleteFunc(usernamesOf(append([]map[string]any{request.Current}, request.Owned...)...), func(name string) bool {
		return slices.ContainsFunc(desired, func(c credential) bool { return c.username == name })
	})
	if len(removed) > 0 {
		// AWS's success answer to the delete confirms the removal, even when no list shows it yet.
		calls = append(calls,
			awsapi.MemberCall{Removes: usernameItems(removed), Call: func() error { return h.deleteCall(ctx, request.Region(), vc, removed) }},
			awsapi.MemberCall{Call: func() error { return h.settleRemoved(ctx, request.Region(), vc, removed) }},
		)
	}
	set := slices.DeleteFunc(slices.Clone(desired), func(c credential) bool {
		return slices.Contains(current, c.username) && !sent[c.username]
	})
	if len(set) > 0 {
		added := []string{}
		for _, c := range set {
			if !slices.Contains(current, c.username) {
				added = append(added, c.username)
			}
		}
		calls = append(calls, awsapi.MemberCall{Adds: usernameItems(added), Call: func() error { return h.put(ctx, request.Region(), vc, set) }})
	}
	return awsapi.ChangeMembers(h.Options().Members, request.Owned, request.Checkpoint, request.Desired[voiceConnectorIDProperty], calls...)
}

// usernameItems returns the usernames as items of the Credentials property, without passwords.
func usernameItems(usernames []string) []any {
	out := []any{}
	for _, name := range usernames {
		out = append(out, map[string]any{usernameField: name})
	}
	return out
}

// sentPasswords returns the usernames whose password the properties of an update hold, because UCP sends it.
func sentPasswords(properties map[string]any) map[string]bool {
	out := map[string]bool{}
	list, _ := properties[credentialsProperty].([]any)
	for _, item := range list {
		object, _ := item.(map[string]any)
		name, _ := object[usernameField].(string)
		if password, _ := object[passwordField].(string); name != "" && password != "" {
			out[name] = true
		}
	}
	return out
}

// Delete fails, because a delete removes only the credentials the template set. UCP calls DeleteScoped instead.
func (h *TerminationCredentials) Delete(ctx context.Context, scope cloudresource.Scope, identifier string) error {
	return fmt.Errorf("the native handler for %s deletes only the credentials Radius manages, with DeleteScoped", credentialsType)
}

// DeleteScoped deletes the credentials whose usernames managed lists, in one call. It doesn't list them first, because
// a list right after a Put can still miss them, and AWS deletes a username the Voice Connector doesn't have without an
// error. It returns ErrNotFound when managed lists no usernames, or AWS has no such Voice Connector.
func (h *TerminationCredentials) DeleteScoped(ctx context.Context, scope cloudresource.Scope, identifier string, managed []map[string]any) error {
	region := native.Region(scope)
	vc, err := voiceConnectorOf(identifier, managed...)
	if err != nil {
		return err
	}
	names := usernamesOf(managed...)
	if len(names) == 0 {
		return native.ErrNotFound
	}
	return awsapi.Rejected(awsapi.NotFound(h.remove(ctx, region, vc, names), notFoundCode))
}

// List fails, because credentials can't be listed by the identifiers UCP generates.
func (h *TerminationCredentials) List(ctx context.Context, scope cloudresource.Scope) ([]native.Resource, error) {
	return nil, fmt.Errorf("the AWS type %s can't be listed", credentialsType)
}

// Progress reports every operation as done, because a Put or a delete waited until a list showed it.
func (h *TerminationCredentials) Progress(ctx context.Context, scope cloudresource.Scope, identifier string, op native.Operation) (native.Progress, error) {
	return native.Progress{Done: true}, nil
}
