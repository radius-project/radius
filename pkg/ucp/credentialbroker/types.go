// Copyright 2026 The Radius Authors.
// Licensed under the Apache License, Version 2.0.

// Package credentialbroker defines the wire contract and client for UCP's
// credential broker. The broker is the only component that resolves registered
// AWS and Azure credentials and the remote target kubeconfig; callers receive
// short-lived tokens, never the registered secret or kubeconfig, and only for
// the operation they currently hold.
package credentialbroker

import (
	"context"
	"strings"
	"time"

	"github.com/radius-project/radius/pkg/authz/execution"
)

const (
	// PathPrefix is the internal-listener prefix reserved for the broker.
	PathPrefix = "/internal/credentials"

	// AWSTokenPath issues temporary AWS credentials for the presented grant.
	AWSTokenPath = "/internal/credentials/aws/token"

	// AzureTokenPath issues an Azure Resource Manager access token for the presented grant.
	AzureTokenPath = "/internal/credentials/azure/token"

	// AzureResourceManagerScope is the only Azure token scope the broker issues.
	AzureResourceManagerScope = "https://management.azure.com/.default"
)

// IsPath reports whether path is reserved for the broker, so that no broker
// path can fall through to another internal route.
func IsPath(path string) bool { return path == PathPrefix || strings.HasPrefix(path, PathPrefix+"/") }

// Grant identifies the operation the caller currently holds. It is not a
// credential: the broker re-reads the execution record and lease and admits the
// request only when the authenticated caller is the current holder.
type Grant struct {
	Envelope execution.Envelope `json:"envelope"`
	Attempt  execution.Attempt  `json:"attempt"`
	Work     Work               `json:"work"`
}

// Work is the wire form of execution.RoutedWork.
type Work struct {
	ResourceID string `json:"resourceId"`
	Action     string `json:"action"`
	Input      Input  `json:"input"`
}

// Input is the wire form of execution.Input and carries every field the input
// hash covers. Body and RecipeParameters are the exact approved bytes and are
// encoded as base64 by encoding/json.
type Input struct {
	Method           string                     `json:"method"`
	Path             string                     `json:"path"`
	APIVersion       string                     `json:"apiVersion"`
	IfMatch          string                     `json:"ifMatch,omitempty"`
	IfNoneMatch      string                     `json:"ifNoneMatch,omitempty"`
	ContentType      string                     `json:"contentType,omitempty"`
	SystemData       string                     `json:"systemData,omitempty"`
	Body             []byte                     `json:"body,omitempty"`
	Recipe           *execution.RecipeReference `json:"recipe,omitempty"`
	RecipeParameters []byte                     `json:"recipeParameters,omitempty"`
	Force            bool                       `json:"force,omitempty"`
}

// NewGrant builds a grant from the holder's claim of an operation.
func NewGrant(envelope execution.Envelope, attempt execution.Attempt, work execution.RoutedWork) Grant {
	return Grant{
		Envelope: envelope,
		Attempt:  attempt,
		Work: Work{
			ResourceID: work.ResourceID,
			Action:     work.Action,
			Input: Input{
				Method:           work.Input.Method,
				Path:             work.Input.Path,
				APIVersion:       work.Input.APIVersion,
				IfMatch:          work.Input.IfMatch,
				IfNoneMatch:      work.Input.IfNoneMatch,
				ContentType:      work.Input.ContentType,
				SystemData:       work.Input.SystemData,
				Body:             work.Input.Body,
				Recipe:           work.Input.Recipe,
				RecipeParameters: work.Input.RecipeParameters,
				Force:            work.Input.Force,
			},
		},
	}
}

// RoutedWork converts the wire form back to the execution model.
func (g Grant) RoutedWork() execution.RoutedWork {
	return execution.RoutedWork{
		ResourceID: g.Work.ResourceID,
		Action:     g.Work.Action,
		Input: execution.Input{
			Method:           g.Work.Input.Method,
			Path:             g.Work.Input.Path,
			APIVersion:       g.Work.Input.APIVersion,
			IfMatch:          g.Work.Input.IfMatch,
			IfNoneMatch:      g.Work.Input.IfNoneMatch,
			ContentType:      g.Work.Input.ContentType,
			SystemData:       g.Work.Input.SystemData,
			Body:             g.Work.Input.Body,
			Recipe:           g.Work.Input.Recipe,
			RecipeParameters: g.Work.Input.RecipeParameters,
			Force:            g.Work.Input.Force,
		},
	}
}

// AWSTokenRequest is the body of a request to AWSTokenPath.
type AWSTokenRequest struct {
	Grant Grant `json:"grant"`
}

// AWSToken is a temporary AWS credential with the registered identity's
// permissions. Region is the environment's region. It remains valid until
// Expiration even if the grant is revoked after issuance.
type AWSToken struct {
	AccessKeyID     string    `json:"accessKeyId"`
	SecretAccessKey string    `json:"secretAccessKey"`
	SessionToken    string    `json:"sessionToken"`
	Expiration      time.Time `json:"expiration"`
	AccountID       string    `json:"accountId"`
	Region          string    `json:"region"`
}

// AzureTokenRequest is the body of a request to AzureTokenPath.
type AzureTokenRequest struct {
	Grant Grant  `json:"grant"`
	Scope string `json:"scope"`
}

// AzureToken is an Azure Resource Manager access token for the registered
// identity. It carries all of that identity's Azure permissions and remains
// valid until ExpiresOn even if the grant is revoked after issuance.
type AzureToken struct {
	Token     string    `json:"token"`
	ExpiresOn time.Time `json:"expiresOn"`
}

// AWSTokenIssuer issues AWS tokens for a grant. The HTTP Client and UCP's
// in-process broker both implement it.
type AWSTokenIssuer interface {
	AWSToken(ctx context.Context, grant Grant) (*AWSToken, error)
}

// AzureTokenIssuer issues Azure tokens for a grant. The HTTP Client and UCP's
// in-process broker both implement it.
type AzureTokenIssuer interface {
	AzureToken(ctx context.Context, grant Grant, scope string) (*AzureToken, error)
}

// AWSPlaneWork is one UCP AWS-plane request that UCP has already checked
// against an execution record. It carries only IDs and the routed action; the
// broker re-reads the record rather than trusting a caller's copy.
type AWSPlaneWork struct {
	// RecordID is the execution record UCP bound to the request.
	RecordID string
	// ResourceID is the UCP AWS-plane resource the request acts on.
	ResourceID string
	// Action is the permission UCP's route mapping derived for the request,
	// such as AWS.S3/Bucket/write.
	Action string
}

// AWSPlaneTokenIssuer issues AWS tokens for UCP's own AWS plane. Only UCP's
// in-process broker implements it; there is no HTTP route for it.
type AWSPlaneTokenIssuer interface {
	AWSPlaneToken(ctx context.Context, work AWSPlaneWork) (*AWSToken, error)
}

// AWSPlaneBinding returns the AWS-plane work bound to a request context.
// UCP's execution-record check on AWS-plane requests binds it; ok is false
// when no record is bound.
type AWSPlaneBinding interface {
	BoundAWSPlaneWork(ctx context.Context) (work AWSPlaneWork, ok bool)
}
