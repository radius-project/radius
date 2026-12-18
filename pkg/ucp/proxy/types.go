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
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
)

// DirectorFunc is a function that modifies the request before it is sent to the downstream server.
type DirectorFunc = func(r *http.Request)

// ResponderFunc is a function that modifies the response before it is sent to the client.
type ResponderFunc = func(r *http.Response) error

// ErrorHandlerFunc is a function that handles errors that occur during the request.
type ErrorHandlerFunc = func(w http.ResponseWriter, r *http.Request, err error)

// ReverseProxy defines the interface for a reverse proxy.
type ReverseProxy interface {
	http.Handler
}

// ReverseProxyOptions defines the options for creating a reverse proxy.
type ReverseProxyOptions struct {
	// RoundTripper is the round tripper used by the reverse proxy to send requests.
	RoundTripper http.RoundTripper
}

type ReverseProxyBuilder struct {
	// Downstream is the URL of the downstream server. This is the URL of the destination.
	//
	// The downstream URL will replace the request URL's scheme, host, and port. If the downstream
	// URL contains a path, it will be pre-pended to the request URL's path.
	Downstream *url.URL

	// EnableLogging enables a set of logging middleware for the proxy.
	EnableLogging bool

	// Directors is the set of director functions to be applied to the reverse proxy.
	// Directors are applied in order and modify the request before it is sent to the downstream server.
	Directors []DirectorFunc

	// Responders is the set of responder functions to be applied to the reverse proxy.
	// Responses are applied in REVERSE order and modify the response before it is sent to the client.
	Responders []ResponderFunc

	// ErrorHandler is the error handler function to be applied to the reverse proxy.
	// The error handler is called when an Golang error. This is NOT called for HTTP errors such
	// as 404 or 500.
	ErrorHandler ErrorHandlerFunc

	// Transport is the transport set on the created httputil.ReverseProxy.
	Transport http.RoundTripper
}

// Build configures a ReverseProxy with the given parameters and returns a http.HandlerFunc.
func (builder *ReverseProxyBuilder) Build() ReverseProxy {
	rp := &httputil.ReverseProxy{}

	// We don't consider workaround28169 optional :-/ the default behavior is just broken.
	//
	// We don't want to propagate the Kubernetes authentication headers to the downstream server.
	directors := []DirectorFunc{workaround28169, filterKubernetesAPIServerHeaders}
	directors = append(directors, builder.Directors...)

	responders := builder.Responders

	errorHandler := defaultErrorHandler
	if builder.ErrorHandler != nil {
		errorHandler = builder.ErrorHandler
	}

	if builder.EnableLogging {
		// Insert handlers before AND after for logging.
		directors = append([]DirectorFunc{logUpstreamRequest}, directors...)
		directors = append(directors, logDownstreamRequest)

		responders = append([]ResponderFunc{logUpstreamResponse}, responders...)
		responders = append(responders, logDownstreamResponse)

		errorHandler = logConnectionError(errorHandler)
	}

	rp.Transport = builder.Transport
	rp.Rewrite = rewrite(builder.Downstream, directors)
	rp.ModifyResponse = responder(responders)
	rp.ErrorHandler = errorHandler

	return rp
}

func rewrite(target *url.URL, directors []DirectorFunc) func(*httputil.ProxyRequest) {
	return func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = pr.In.Host
		pr.Out.Header["X-Forwarded-For"] = pr.In.Header["X-Forwarded-For"]
		pr.SetXForwarded()

		// httputil.ReverseProxy clones the inbound request before its body has
		// been read, and Request.Clone deep-copies Trailer, so the outbound map
		// holds only the announced keys with empty values. Point the outbound
		// request at the inbound trailer map instead: the server fills it in
		// when the body reaches EOF, which is before the transport writes the
		// outbound trailer, so the client's values reach the downstream plane.
		//
		// The alias alone is not enough. A RoundTripper below this one may clone
		// the request again - otelhttp.NewTransport does - and copy the map back
		// to empty values. Carry the live map on the context, which survives a
		// clone, so RestoreTrailers can put it on the request that is sent. The
		// context may already carry a live map from a caller that cloned the
		// inbound request before the proxy saw it, and that map is the one the
		// server fills in, so it wins over pr.In's copy.
		if pr.In.Trailer != nil {
			pr.Out.Trailer = pr.In.Trailer
			if LiveTrailer(pr.Out.Context()) == nil {
				// ReverseProxy reads pr.Out back after Rewrite returns.
				pr.Out = pr.Out.WithContext(WithLiveTrailer(pr.Out.Context(), pr.In.Trailer))
			}
		}

		for _, director := range directors {
			director(pr.Out)
		}
	}
}

func responder(directors []ResponderFunc) ResponderFunc {
	return func(r *http.Response) error {
		for _, director := range slices.Backward(directors) {
			err := director(r)
			if err != nil {
				return err
			}
		}

		return nil
	}
}

func workaround28169(r *http.Request) {
	// See: https://github.com/golang/go/issues/28168
	//
	// The built-in support will get the Host header wrong, which is a big problem. Almost every
	// significant service validates its Host header.
	r.Host = r.URL.Host
}

func defaultErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	w.WriteHeader(http.StatusBadGateway)
}
