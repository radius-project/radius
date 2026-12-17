// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

package callbackfacts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	model "github.com/radius-project/radius/pkg/authz/execution"
	"github.com/radius-project/radius/pkg/components/database"
	"github.com/radius-project/radius/pkg/components/database/inmemory"
	"github.com/radius-project/radius/pkg/ucp/authorization"
	"github.com/radius-project/radius/pkg/ucp/resources"
	"github.com/stretchr/testify/require"
)

const (
	scope     = "/planes/radius/local/resourceGroups/test/providers/"
	app       = scope + "Applications.Core/applications/app"
	env       = scope + "Applications.Core/environments/env"
	modernEnv = scope + "Radius.Core/environments/env"
	container = scope + "Applications.Core/containers/web"
	cache     = scope + "Applications.Datastores/redisCaches/cache"
	secret    = scope + "Applications.Core/secretStores/secret"
	volume    = scope + "Applications.Core/volumes/volume"
	version   = "2023-10-01-preview"
)

type getterFunc func(context.Context, string, ...database.GetOptions) (*database.Object, error)

func (f getterFunc) Get(ctx context.Context, id string, options ...database.GetOptions) (*database.Object, error) {
	return f(ctx, id, options...)
}

func newInspector(t *testing.T, getter ResourceGetter) *Inspector {
	t.Helper()
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	i, err := NewInspector(catalog, getter)
	require.NoError(t, err)
	return i
}

func save(t *testing.T, db *inmemory.Client, id string, properties map[string]any) {
	t.Helper()
	parsed, err := resources.ParseResource(id)
	require.NoError(t, err)
	require.NoError(t, db.Save(t.Context(), &database.Object{
		Metadata: database.Metadata{ID: id},
		Data:     map[string]any{"id": id, "type": parsed.Type(), "name": parsed.Name(), "properties": properties},
	}))
}

func fixture(t *testing.T) (*inmemory.Client, model.Input) {
	t.Helper()
	db := inmemory.NewClient()
	save(t, db, app, map[string]any{"environment": env})
	save(t, db, env, map[string]any{})
	save(t, db, modernEnv, map[string]any{})
	for _, id := range []string{cache, secret, volume} {
		save(t, db, id, map[string]any{})
	}
	return db, model.Input{Method: http.MethodPut, Path: container, APIVersion: version,
		Body: []byte(`{"properties":{"application":"` + app + `","container":{"image":"nginx"}}}`)}
}

func bodyWith(t *testing.T, input model.Input, edit func(map[string]any, map[string]any)) model.Input {
	t.Helper()
	var body map[string]any
	require.NoError(t, json.Unmarshal(input.Body, &body))
	properties, ok := body["properties"].(map[string]any)
	require.True(t, ok)
	edit(body, properties)
	var err error
	input.Body, err = json.Marshal(body)
	require.NoError(t, err)
	return input
}

func check(permission, target string) authorization.Check {
	return authorization.Check{Permission: permission, Target: strings.ToLower(target)}
}

func TestInspectAssociations(t *testing.T) {
	for _, tc := range []struct {
		name, path, apiVersion, body, application string
	}{
		{"legacy application", app, version, `{"properties":{"environment":"` + env + `"}}`, app},
		{"modern application", scope + "Radius.Core/applications/app", "2025-08-01-preview", `{"properties":{"environment":"` + env + `"}}`, scope + "Radius.Core/applications/app"},
		{"inherited environment", container, version, `{"properties":{"application":"` + app + `","container":{"image":"i"}}}`, app},
		{"explicit environment", container, version, `{"properties":{"application":"` + app + `","environment":"` + env + `","container":{"image":"i"}}}`, app},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, _ := fixture(t)
			input := model.Input{Method: http.MethodPut, Path: tc.path, APIVersion: tc.apiVersion, Body: []byte(tc.body)}
			facts, err := newInspector(t, db).Inspect(t.Context(), input)
			require.NoError(t, err)
			hash, err := input.Hash()
			require.NoError(t, err)
			require.Equal(t, hash, facts.InputHash)
			require.Equal(t, strings.ToLower(tc.application), facts.Application)
			require.Equal(t, strings.ToLower(env), facts.Environment)
			id, err := resources.ParseResource(tc.path)
			require.NoError(t, err)
			want := []authorization.Check{check(id.Type()+"/write", tc.path), check("Applications.Core/environments/use/action", env)}
			if tc.path == container {
				want = append(want, check("Applications.Core/applications/write", app))
			}
			require.ElementsMatch(t, want, facts.DirectChecks)
			wantReads := []string{strings.ToLower(env)}
			if tc.path == container {
				wantReads = append(wantReads, strings.ToLower(app))
			}
			var reads []string
			for _, r := range facts.Reads {
				require.NotEmpty(t, r.ETag)
				reads = append(reads, r.ResourceID)
			}
			require.ElementsMatch(t, wantReads, reads)
		})
	}
}

func TestInspectDirectReferences(t *testing.T) {
	db, input := fixture(t)
	input.Body = []byte(`{"properties":{"application":"` + app + `","connections":{
		"cache":{"source":"` + cache + `"},"again":{"source":"` + cache + `"},"url":{"source":"https://example.test"}},
		"container":{"image":"i","env":{"K":{"valueFrom":{"secretRef":{"source":"k8s-secret","key":"k"}}},
		"S":{"valueFrom":{"secretRef":{"source":"` + secret + `","key":"k"}}}},
		"volumes":{"data":{"kind":"persistent","source":"` + volume + `"}}}}}`)
	i := newInspector(t, db)
	facts, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	require.ElementsMatch(t, []authorization.Check{
		check("Applications.Core/containers/write", container),
		check("Applications.Core/applications/write", app),
		check("Applications.Core/environments/use/action", env),
		check("Applications.Datastores/redisCaches/connect/action", cache),
		check("Applications.Core/secretStores/connect/action", secret),
		check("Applications.Core/volumes/connect/action", volume),
	}, facts.DirectChecks)
	require.Len(t, facts.Reads, 5)
	require.NoError(t, db.Delete(t.Context(), cache))
	facts, err = i.Inspect(t.Context(), input)
	require.Error(t, err)
	require.Equal(t, PUTFacts{}, facts)
}

func TestInspectRejectsInput(t *testing.T) {
	tests := map[string]func(*testing.T, model.Input) model.Input{
		"wrong API version": func(_ *testing.T, in model.Input) model.Input { in.APIVersion = "2025-08-01-preview"; return in },
		"unsupported type":  func(_ *testing.T, in model.Input) model.Input { in.Path = cache; return in },
		"collection": func(_ *testing.T, in model.Input) model.Input {
			in.Path = strings.TrimSuffix(container, "/web")
			return in
		},
		"escaped path": func(_ *testing.T, in model.Input) model.Input { in.Path += "%2fother"; return in },
		"recipe input": func(_ *testing.T, in model.Input) model.Input { in.Recipe = &model.RecipeReference{}; return in },
		"duplicate JSON key": func(_ *testing.T, in model.Input) model.Input {
			in.Body = []byte(`{"properties":{},"properties":{}}`)
			return in
		},
		"null JSON":    func(_ *testing.T, in model.Input) model.Input { in.Body = []byte(`null`); return in },
		"missing body": func(_ *testing.T, in model.Input) model.Input { in.Body = nil; return in },
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete, http.MethodPatch, http.MethodPost} {
		tests[method] = func(_ *testing.T, in model.Input) model.Input { in.Method = method; return in }
	}
	for name, edit := range map[string]func(map[string]any, map[string]any){
		"body id mismatch":                func(b, _ map[string]any) { b["id"] = app },
		"body name mismatch":              func(b, _ map[string]any) { b["name"] = "elsewhere" },
		"body type mismatch":              func(b, _ map[string]any) { b["type"] = "Applications.Core/applications" },
		"body identity null":              func(b, _ map[string]any) { b["id"] = nil },
		"confusable properties":           func(b, p map[string]any) { b["Properties"] = p },
		"confusable application":          func(_, p map[string]any) { p["Application"] = app },
		"confusable optional environment": func(_, p map[string]any) { p["Environment"] = modernEnv },
		"conflicting environment":         func(_, p map[string]any) { p["environment"] = modernEnv },
		"wrong application type":          func(_, p map[string]any) { p["application"] = env },
		"missing application":             func(_, p map[string]any) { delete(p, "application") },
		"null environment":                func(_, p map[string]any) { p["environment"] = nil },
		"recipe field":                    func(_, p map[string]any) { p["recipe"] = map[string]any{"name": "default"} },
		"null recipe field":               func(_, p map[string]any) { p["recipe"] = nil },
		"runtime override":                func(_, p map[string]any) { p["runtimes"] = map[string]any{} },
		"external identity":               func(_, p map[string]any) { p["identity"] = map[string]any{} },
		"manual provisioning":             func(_, p map[string]any) { p["resourceProvisioning"] = "manual" },
		"manual resources":                func(_, p map[string]any) { p["resources"] = []any{map[string]any{"id": cache}} },
		"unknown extension":               func(_, p map[string]any) { p["extensions"] = []any{map[string]any{"kind": "other"}} },
		"cloud connection": func(_, p map[string]any) {
			p["connections"] = map[string]any{"x": map[string]any{"source": "/subscriptions/s/resourceGroups/g/providers/Microsoft.KeyVault/vaults/v"}}
		},
		"unknown reference permission": func(_, p map[string]any) {
			p["connections"] = map[string]any{"x": map[string]any{"source": scope + "Unknown.Provider/widgets/w"}}
		},
	} {
		tests[name] = func(t *testing.T, in model.Input) model.Input { return bodyWith(t, in, edit) }
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, input := fixture(t)
			facts, err := newInspector(t, db).Inspect(t.Context(), mutate(t, input))
			require.Error(t, err)
			require.Equal(t, PUTFacts{}, facts)
		})
	}
}

func TestInspectReadFailures(t *testing.T) {
	for name, mutate := range map[string]func(*database.Object) (*database.Object, error){
		"unavailable":       func(_ *database.Object) (*database.Object, error) { return nil, errors.New("unavailable") },
		"not found":         func(_ *database.Object) (*database.Object, error) { return nil, &database.ErrNotFound{ID: app} },
		"nil result":        func(_ *database.Object) (*database.Object, error) { return nil, nil },
		"wrong metadata id": func(o *database.Object) (*database.Object, error) { o.ID = env; return o, nil },
		"missing etag":      func(o *database.Object) (*database.Object, error) { o.ETag = ""; return o, nil },
		"wrong embedded id": func(o *database.Object) (*database.Object, error) { o.Data.(map[string]any)["id"] = env; return o, nil },
		"wrong type": func(o *database.Object) (*database.Object, error) {
			o.Data.(map[string]any)["type"] = "Applications.Core/environments"
			return o, nil
		},
		"null properties": func(o *database.Object) (*database.Object, error) {
			o.Data.(map[string]any)["properties"] = nil
			return o, nil
		},
		"invalid data": func(o *database.Object) (*database.Object, error) { o.Data = []any{}; return o, nil },
		"missing association": func(o *database.Object) (*database.Object, error) {
			o.Data.(map[string]any)["properties"] = map[string]any{}
			return o, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, input := fixture(t)
			reader := getterFunc(func(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
				o, err := db.Get(ctx, id, opts...)
				require.NoError(t, err)
				return mutate(o)
			})
			facts, err := newInspector(t, reader).Inspect(t.Context(), input)
			require.Error(t, err)
			require.Equal(t, PUTFacts{}, facts)
		})
	}
}

func TestInspectIsolationAndLiveState(t *testing.T) {
	db, input := fixture(t)
	original := append([]byte(nil), input.Body...)
	var application *database.Object
	reader := getterFunc(func(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
		// Mutation is sequential, after the inspector has copied the input
		// and, on the second read, the previously returned application.
		for n := range input.Body {
			input.Body[n] = ' '
		}
		if application != nil {
			application.Data.(map[string]any)["properties"].(map[string]any)["environment"] = modernEnv
		}
		o, err := db.Get(ctx, id, opts...)
		if model.SameID(id, app) {
			application = o
		}
		return o, err
	})
	facts, err := newInspector(t, reader).Inspect(t.Context(), input)
	require.NoError(t, err)
	input.Body = original
	hash, err := input.Hash()
	require.NoError(t, err)
	require.Equal(t, hash, facts.InputHash)
	require.Equal(t, strings.ToLower(env), facts.Environment)

	i := newInspector(t, db)
	facts.DirectChecks[0].Target = "forged"
	facts.Reads[0].ResourceID = "forged"
	next, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	require.NotContains(t, next.DirectChecks, facts.DirectChecks[0])
	require.NotContains(t, next.Reads, facts.Reads[0])

	save(t, db, app, map[string]any{"environment": modernEnv})
	changed, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, next.InputHash, changed.InputHash)
	require.Equal(t, strings.ToLower(modernEnv), changed.Environment)
	require.NotEqual(t, next.Reads, changed.Reads)
	require.Contains(t, changed.DirectChecks, check("Radius.Core/environments/use/action", modernEnv))
	require.NoError(t, db.Delete(t.Context(), modernEnv))
	empty, err := i.Inspect(t.Context(), input)
	require.Error(t, err)
	require.Equal(t, PUTFacts{}, empty)
}

func TestInspectInputHashTracksActualWork(t *testing.T) {
	db, input := fixture(t)
	i := newInspector(t, db)
	first, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	input = bodyWith(t, input, func(_, p map[string]any) {
		p["container"].(map[string]any)["image"] = "different"
	})
	second, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	require.NotEqual(t, first.InputHash, second.InputHash)
	input.Path += "-other"
	third, err := i.Inspect(t.Context(), input)
	require.NoError(t, err)
	require.NotEqual(t, second.InputHash, third.InputHash)
	require.Contains(t, third.DirectChecks, check("Applications.Core/containers/write", input.Path))
	require.NotContains(t, third.DirectChecks, check("Applications.Core/containers/write", container))
}

func TestInspectLiveAssociationValidation(t *testing.T) {
	for name, association := range map[string]any{
		"missing": nil, "wrong JSON type": 7, "wrong resource type": cache,
		"non-ASCII": env + "\u212a", "relative": "env", "noncanonical": env + "/",
	} {
		t.Run(name, func(t *testing.T) {
			db, input := fixture(t)
			save(t, db, app, map[string]any{"environment": association})
			if text, ok := association.(string); ok && name == "non-ASCII" {
				save(t, db, text, map[string]any{})
			}
			facts, err := newInspector(t, db).Inspect(t.Context(), input)
			require.Error(t, err)
			require.Equal(t, PUTFacts{}, facts)
		})
	}
	for _, target := range []string{env, modernEnv} {
		t.Run(target, func(t *testing.T) {
			db, input := fixture(t)
			save(t, db, app, map[string]any{"environment": target})
			reader := getterFunc(func(ctx context.Context, id string, opts ...database.GetOptions) (*database.Object, error) {
				o, err := db.Get(ctx, id, opts...)
				if model.SameID(id, target) {
					require.NoError(t, err)
					o.Data.(map[string]any)["id"] = app
				}
				return o, err
			})
			facts, err := newInspector(t, reader).Inspect(t.Context(), input)
			require.Error(t, err)
			require.Equal(t, PUTFacts{}, facts)
		})
	}
	t.Run("malformed environment data", func(t *testing.T) {
		db, input := fixture(t)
		save(t, db, env, map[string]any{"compute": "not an object"})
		facts, err := newInspector(t, db).Inspect(t.Context(), input)
		require.Error(t, err)
		require.Equal(t, PUTFacts{}, facts)
	})
}

func TestInspectConstructionCancellationAndConcurrency(t *testing.T) {
	catalog, err := authorization.NewCatalog(nil)
	require.NoError(t, err)
	_, err = NewInspector(catalog, nil)
	require.Error(t, err)
	db, input := fixture(t)
	_, err = NewInspector(nil, db)
	require.Error(t, err)
	i := newInspector(t, db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	facts, err := i.Inspect(ctx, input)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, PUTFacts{}, facts)
	for _, uninitialized := range []*Inspector{nil, {}} {
		facts, err := uninitialized.Inspect(t.Context(), input)
		require.Error(t, err)
		require.Equal(t, PUTFacts{}, facts)
	}
	for n := range 8 {
		t.Run(string(rune('a'+n)), func(t *testing.T) {
			t.Parallel()
			facts, err := i.Inspect(t.Context(), input)
			require.NoError(t, err)
			require.Equal(t, strings.ToLower(env), facts.Environment)
		})
	}
}
