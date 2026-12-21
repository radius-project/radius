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

package loadedtrust

import (
	"errors"
	"io"
	"net/http"
	"slices"

	"github.com/radius-project/radius/pkg/authz"
	"github.com/radius-project/radius/pkg/authz/mtls"
	"github.com/radius-project/radius/pkg/ucp/ucplog"
)

// NewReceiver returns the handler for mtls.LoadedTrustReportPath. A report is the
// caller's own claim about the trust anchors its outbound client connections verify
// UCP against; it says nothing about the anchors the caller's server verifies inbound
// clients with, which is a separate source. It must be
// served by mtls.ListenAndServe, which verifies the caller's pod-bound token
// strictly and attaches the caller. authorization is UCP's own. It accepts a report
// only when:
//   - the verified component is a reporting caller and matches the report;
//   - the report's pod UID equals the token's pod claim;
//   - the report's provider is UCP's provider; and
//   - with the Radius provider, the root of the certificate UCP presented on this
//     connection is one of the reported anchors, and the receivers are UCP's SPIFFE ID.
func NewReceiver(store *Store, authorization authz.Options) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		identity, verified := authz.IdentityFromContext(r.Context())
		caller, bound := mtls.LoadedTrustCallerFromContext(r.Context())
		switch {
		case !verified || !bound:
			http.Error(w, "pod-bound internal identity required", http.StatusUnauthorized)
			return
		case !slices.Contains(reportingCallers, identity.Component):
			http.Error(w, "component may not report loaded trust", http.StatusForbidden)
			return
		case r.Method != http.MethodPost:
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxReportBytes))
		if err != nil {
			http.Error(w, "loaded-trust report too large", http.StatusRequestEntityTooLarge)
			return
		}
		report, err := DecodeReport(body)
		if err == nil {
			err = bindReport(report, identity, caller, authorization)
		}
		if err != nil {
			ucplog.FromContextOrDiscard(r.Context()).Info("Rejected loaded-trust report", "component", identity.Component, "reason", err.Error())
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch err := store.Put(report, caller.Served.LeafSHA256); {
		case errors.Is(err, errStaleReport):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, errStoreFull):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case err != nil:
			http.Error(w, "failed to store loaded-trust report", http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
}

func bindReport(report Report, identity authz.Identity, caller mtls.LoadedTrustCaller, authorization authz.Options) error {
	switch {
	case report.Component != identity.Component:
		return errors.New("report component differs from the verified caller")
	case report.Namespace != authorization.Namespace || identity.Namespace != authorization.Namespace:
		return errors.New("report namespace differs from UCP's namespace")
	case report.PodUID != caller.Pod.UID:
		return errors.New("report podUid differs from the caller's pod-bound token")
	case report.Provider != authorization.EffectiveTLSProvider():
		return errors.New("report provider differs from UCP's provider")
	case report.Provider != authz.TLSProviderRadius:
		return nil
	}
	if len(caller.Served.RootSHA256) == 0 {
		return errors.New("report connection has no Radius-managed TLS state")
	}
	authority := report.Authorities[0]
	if !slices.ContainsFunc(caller.Served.RootSHA256, func(root string) bool { return slices.Contains(authority.CASHA256, root) }) {
		return errors.New("reported anchors do not include the root UCP presented on this connection")
	}
	expected, err := ExpectedReceivers(report.Component, authorization.TrustDomain, authorization.Namespace)
	if err != nil || !slices.Equal(expected, authority.Receivers) {
		return errors.New("reported receivers differ from the caller's expected receivers")
	}
	return nil
}
