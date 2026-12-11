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

package proxy

import (
	"context"
	"net/http"
)

// liveTrailerKey identifies the inbound request's trailer map on a request context.
type liveTrailerKey struct{}

// WithLiveTrailer returns a context carrying trailer, the trailer map of the request the client
// sent.
//
// A trailer's values only exist once the request body reaches EOF, and Request.Clone deep-copies
// Trailer, so every clone taken before then holds the announced keys with empty values. The
// context survives those clones, so it can carry the one map the server fills in, and
// RestoreTrailers puts that map back on the request that is finally sent.
func WithLiveTrailer(ctx context.Context, trailer http.Header) context.Context {
	if len(trailer) == 0 {
		return ctx
	}

	return context.WithValue(ctx, liveTrailerKey{}, trailer)
}

// LiveTrailer returns the trailer map WithLiveTrailer put on ctx, or nil when it holds none.
func LiveTrailer(ctx context.Context) http.Header {
	trailer, _ := ctx.Value(liveTrailerKey{}).(http.Header)
	return trailer
}

// RestoreTrailers returns a RoundTripper that points the request it sends at the live trailer map
// from the request's context, so the values a client sends after its body reach the downstream
// server instead of arriving empty.
//
// Install it BELOW every RoundTripper that clones the request, otelhttp.NewTransport in
// particular: a clone taken after this runs copies the trailer map again and undoes the work. The
// wrapped RoundTripper must not clone the request either, which holds for http.Transport.
func RestoreTrailers(next http.RoundTripper) http.RoundTripper {
	return restoreTrailers{next: next}
}

type restoreTrailers struct {
	next http.RoundTripper
}

// RoundTrip implements http.RoundTripper.
func (rt restoreTrailers) RoundTrip(r *http.Request) (*http.Response, error) {
	trailer := LiveTrailer(r.Context())

	// A request that announces no trailer has nothing to forward, and the live map is absent
	// whenever the proxy was not the one that prepared this request.
	if trailer == nil || r.Trailer == nil {
		return rt.next.RoundTrip(r)
	}

	// RoundTrippers must not modify the request they are given. WithContext copies it shallowly,
	// which leaves the caller's request alone and, unlike Clone, does not deep-copy the map that
	// is about to be installed.
	out := r.WithContext(r.Context())
	out.Trailer = trailer

	return rt.next.RoundTrip(out)
}
