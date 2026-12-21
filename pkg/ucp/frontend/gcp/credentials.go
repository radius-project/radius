package gcp

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/radius-project/radius/pkg/components/secret"
	"github.com/radius-project/radius/pkg/to"
	ucpapi "github.com/radius-project/radius/pkg/ucp/api/v20231001preview"
	"github.com/radius-project/radius/pkg/ucp/credentials"
)

const credentialType = "System.GCP/credentials"

func serveCredential(client secret.Client, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name := chi.URLParam(r, "name")
	if !namePattern.MatchString(name) || len(name) > 63 {
		writeError(w, http.StatusBadRequest, "InvalidName", "invalid GCP credential name")
		return
	}
	secretName := "ucp-gcp-credential-" + name
	var cred credentials.GCPCredential
	switch r.Method {
	case http.MethodGet:
		record, err := secret.GetSecret[credentials.GCPCredential](ctx, client, secretName)
		if errors.Is(err, &secret.ErrNotFound{}) {
			writeError(w, http.StatusNotFound, "ResourceNotFound", "GCP credential not found")
			return
		}
		if err != nil {
			respondError(ctx, w, err)
			return
		}
		cred = record
	case http.MethodPut:
		request := ucpapi.GcpCredentialResource{}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
		if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeError(w, http.StatusBadRequest, "InvalidBody", "expected a JSON credential resource")
			return
		}
		switch p := request.Properties.(type) {
		case *ucpapi.GcpWorkloadIdentityFederationCredentialProperties:
			cred.Kind = ucpapi.GcpCredentialKindWorkloadIdentityFederation
			cred.Config = json.RawMessage(to.String(p.ExternalAccount))
		case *ucpapi.GcpServiceAccountKeyCredentialProperties:
			cred.Kind = ucpapi.GcpCredentialKindServiceAccountKey
			cred.Config = json.RawMessage(to.String(p.ServiceAccountKey))
		}
		if _, err := cred.TokenSource(ctx, credentials.GCPProjectedTokenFile); err != nil {
			writeError(w, http.StatusBadRequest, "InvalidCredential", err.Error())
			return
		}
		if err := secret.SaveSecret(ctx, client, secretName, cred); err != nil {
			respondError(ctx, w, err)
			return
		}
	case http.MethodDelete:
		if err := client.Delete(ctx, secretName); err != nil && !errors.Is(err, &secret.ErrNotFound{}) {
			respondError(ctx, w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	write(w, http.StatusOK, map[string]any{
		"id": planeID + "/providers/" + credentialType + "/" + name, "name": name, "type": credentialType, "location": "global",
		"properties": map[string]any{"kind": cred.Kind},
	})
}
