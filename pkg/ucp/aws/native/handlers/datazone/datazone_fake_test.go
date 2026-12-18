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

package datazone

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/datazone"
	"github.com/aws/aws-sdk-go-v2/service/datazone/types"
	"github.com/aws/smithy-go"

	"github.com/radius-project/radius/pkg/ucp/aws/awsfake"
	"github.com/radius-project/radius/pkg/ucp/aws/native/awsapi"
	"github.com/radius-project/radius/pkg/ucp/aws/records"
)

const (
	// testRegion is the region of the fake's domains.
	testRegion = "us-west-2"

	// testDomain is a V1 domain of the fake, and testDomainV2 a V2 domain, which alone takes a restricted glossary.
	// Each has the projects testProject and otherProject.
	testDomain   = "dzd-radius1234567"
	testDomainV2 = "dzd_radiusv2abcdef"
	testProject  = "proj1abc"
	otherProject = "proj2abc"

	// validationCode is the code of a value AWS doesn't take, and deniedCode of a domain or project the caller can't
	// use, which AWS also answers for one that doesn't exist, as runs against real AWS showed.
	validationCode = "ValidationException"
	deniedCode     = "AccessDeniedException"
)

// fakeDomains are the fake's domains, by ID, and whether each is a V2 domain.
var fakeDomains = map[string]bool{testDomain: false, testDomainV2: true}

// fault returns the client fault AWS returns with the code.
func fault(code string, format string, args ...any) error {
	return &smithy.GenericAPIError{Code: code, Message: fmt.Sprintf(format, args...), Fault: smithy.FaultClient}
}

// tokenUse is a create that sent a client token: the call, its request, and the ID AWS returned.
type tokenUse struct {
	call    string
	request any
	id      string
}

// fakeAPI is an in-memory DataZone API for glossaries, glossary terms, and asset types. It keeps them in an awsfake
// store, in each type's property format, so the suite's Cloud Control sees the same resources. It follows the rules in
// glossaryAPI, termAPI, and assetTypeAPI, and where AWS's docs are silent it takes the side that is harder for the
// handler, as runs against real AWS showed: a client token is kept for the whole domain, across calls, and AWS answers
// it with the first create's ID even after that resource is deleted, and with ConflictException when it comes with
// other values.
type fakeAPI struct {
	store *awsfake.CloudControl

	mu sync.Mutex

	// errs maps a method name to an error the call returns instead of acting, and calls counts the calls of each.
	errs  map[string]error
	calls map[string]int

	// tokens are the client tokens creates sent, by domain and token.
	tokens map[string]tokenUse

	// next numbers the IDs the fake gives.
	next int

	// assets counts the assets of each asset type, by its identifier, which AWS deletes no asset type with.
	assets map[string]int

	// revisions are the revisions of each asset type, by its identifier, oldest first. AWS numbers them on from the
	// last revision of a deleted asset type with the same name.
	revisions map[string][]map[string]any
	revision  map[string]int

	// kinds are terms, by domain and ID, that a term can relate to and that the suite doesn't count as resources of the
	// type, because the store doesn't hold them.
	kinds map[string]bool

	// stale are glossaries and terms AWS deleted, by type and identifier, with their last properties, which Search
	// still returns. AWS doesn't document how soon Search drops a deleted resource.
	stale map[string]map[string]any

	// searchLag is how long after a create Search still doesn't show the new glossary or term, by UCP's clock
	// (records.Now), and madeAt is when each was made, by identifier.
	searchLag time.Duration
	madeAt    map[string]time.Time
}

var (
	_ GlossaryAPI  = (*fakeAPI)(nil)
	_ TermAPI      = (*fakeAPI)(nil)
	_ AssetTypeAPI = (*fakeAPI)(nil)
)

func newFakeAPI(store *awsfake.CloudControl) *fakeAPI {
	return &fakeAPI{
		store:     store,
		errs:      map[string]error{},
		calls:     map[string]int{},
		tokens:    map[string]tokenUse{},
		assets:    map[string]int{},
		revisions: map[string][]map[string]any{},
		revision:  map[string]int{},
		kinds:     map[string]bool{},
		stale:     map[string]map[string]any{},
		madeAt:    map[string]time.Time{},
	}
}

func (f *fakeAPI) begin(method string) error {
	f.calls[method]++
	return f.errs[method]
}

// newID returns a new ID, prefix and a number, in the form of AWS's IDs.
func (f *fakeAPI) newID(prefix string) string {
	f.next++
	return fmt.Sprintf("%s%012d", prefix, f.next)
}

// project checks the domain and the project a call names. AWS answers a domain or project the caller can't use, and
// one that doesn't exist, with AccessDeniedException.
func project(domain *string, projectID *string) error {
	if domain == nil || !domainID.MatchString(*domain) {
		return fault(validationCode, "domainIdentifier must match dzd[-_][a-zA-Z0-9_-]{1,36}")
	}
	if _, ok := fakeDomains[*domain]; !ok {
		return fault(deniedCode, "User is not permitted to perform operation")
	}
	if projectID == nil {
		return nil
	}
	if !resourceID.MatchString(*projectID) {
		return fault(validationCode, "owningProjectIdentifier must match [a-zA-Z0-9_-]{1,36}")
	}
	if *projectID != testProject && *projectID != otherProject {
		return fault(deniedCode, "User is not permitted to perform operation")
	}
	return nil
}

// token checks a create's client token, and returns the ID of the create that sent it before, or "". AWS keeps a
// token for the whole domain, so a token another call sent is answered as one sent with other values.
func (f *fakeAPI) token(domain string, token *string, call string, request any) (string, error) {
	if token == nil {
		return "", nil
	}
	if len(*token) < 1 || len(*token) > 128 {
		return "", fault(validationCode, "clientToken must have 1 to 128 characters")
	}
	use, ok := f.tokens[domain+"/"+*token]
	if !ok {
		return "", nil
	}
	if use.call != call || !reflect.DeepEqual(use.request, request) {
		return "", fault(conflictCode, "Not fully identical request")
	}
	return use.id, nil
}

// keepToken saves the client token of a create that made the resource with the ID.
func (f *fakeAPI) keepToken(domain string, token *string, call string, request any, id string) {
	if token != nil {
		f.tokens[domain+"/"+*token] = tokenUse{call: call, request: request, id: id}
	}
}

// remove deletes the resource of the type with the identifier, which Search still returns (see stale).
func (f *fakeAPI) remove(typeName string, identifier string) {
	f.stale[typeName+"|"+identifier] = f.store.Resource(typeName, identifier)
	f.store.Remove(typeName, identifier)
}

// searchable returns the glossaries or terms of the domain that Search returns, the ones AWS has and the ones it
// deleted, by identifier, sorted.
func (f *fakeAPI) searchable(typeName string, domain string) ([]string, map[string]map[string]any) {
	found := map[string]map[string]any{}
	for key, properties := range f.stale {
		if t, identifier, _ := strings.Cut(key, "|"); t == typeName {
			found[identifier] = properties
		}
	}
	for _, identifier := range f.store.List(typeName) {
		if made, ok := f.madeAt[identifier]; ok && records.Now().Before(made.Add(f.searchLag)) {
			continue
		}
		found[identifier] = f.store.Resource(typeName, identifier)
	}
	ids := []string{}
	for identifier, properties := range found {
		if properties["DomainIdentifier"] == domain {
			ids = append(ids, identifier)
		}
	}
	slices.Sort(ids)
	return ids, found
}

func (f *fakeAPI) Search(ctx context.Context, in *datazone.SearchInput, _ ...func(*datazone.Options)) (*datazone.SearchOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.begin("Search"); err != nil {
		return nil, err
	}
	if err := project(in.DomainIdentifier, in.OwningProjectIdentifier); err != nil {
		return nil, err
	}
	limit := maxSearchResults
	if in.MaxResults != nil {
		if *in.MaxResults < 1 || *in.MaxResults > maxSearchResults {
			return nil, fault(validationCode, "maxResults must be from 1 to 50")
		}
		limit = int(*in.MaxResults)
	}
	typeName := map[types.InventorySearchScope]string{types.InventorySearchScopeGlossary: glossaryType, types.InventorySearchScopeGlossaryTerm: termType}[in.SearchScope]
	if typeName == "" {
		return nil, fault(validationCode, "the fake searches only GLOSSARY and GLOSSARY_TERM")
	}
	// AWS matched a glossary's name and a term's glossary exactly, and case sensitive, in runs against real AWS, and
	// matched no term by name, so the fake matches only those.
	matches := func(map[string]any) bool { return true }
	if in.Filters != nil {
		filter, ok := in.Filters.(*types.FilterClauseMemberFilter)
		if !ok {
			return nil, fault(validationCode, "the fake takes one filter")
		}
		attribute, value := aws.ToString(filter.Value.Attribute), aws.ToString(filter.Value.Value)
		property := map[string]string{glossaryType + " name": "Name", termType + " glossaryId": "GlossaryIdentifier"}[typeName+" "+attribute]
		if attribute == "owningProjectId" {
			return nil, fault(validationCode, "OwningProjectId cannot be used in the filter clause")
		}
		matches = func(properties map[string]any) bool { return property != "" && properties[property] == value }
	}
	ids, found := f.searchable(typeName, *in.DomainIdentifier)
	ids = slices.DeleteFunc(ids, func(identifier string) bool {
		properties := found[identifier]
		return !matches(properties) || in.OwningProjectIdentifier != nil && properties["OwningProjectIdentifier"] != *in.OwningProjectIdentifier
	})
	start := 0
	if in.NextToken != nil {
		var err error
		if start, err = strconv.Atoi(*in.NextToken); err != nil {
			return nil, fault(validationCode, "invalid nextToken")
		}
	}
	out := &datazone.SearchOutput{}
	for i := start; i < len(ids) && i < start+limit; i++ {
		p := found[ids[i]]
		if typeName == glossaryType {
			out.Items = append(out.Items, &types.SearchInventoryResultItemMemberGlossaryItem{Value: types.GlossaryItem{
				DomainId: in.DomainIdentifier, Id: aws.String(awsapi.String(p, "Id")), Name: aws.String(awsapi.String(p, "Name")),
				OwningProjectId: aws.String(awsapi.String(p, "OwningProjectIdentifier")),
			}})
		} else {
			out.Items = append(out.Items, &types.SearchInventoryResultItemMemberGlossaryTermItem{Value: types.GlossaryTermItem{
				DomainId: in.DomainIdentifier, Id: aws.String(awsapi.String(p, "Id")), Name: aws.String(awsapi.String(p, "Name")),
				GlossaryId: aws.String(awsapi.String(p, "GlossaryIdentifier")),
			}})
		}
	}
	if start+limit < len(ids) {
		out.NextToken = aws.String(strconv.Itoa(start + limit))
	}
	return out, nil
}

// checkLength returns a ValidationException when a value AWS takes is set outside min to max characters.
func checkLength(name string, value *string, min int, max int) error {
	if value != nil && !lengthBetween(min, max)(*value) {
		return fault(validationCode, "%s must have %d to %d characters", name, min, max)
	}
	return nil
}
