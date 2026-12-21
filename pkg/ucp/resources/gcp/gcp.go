// Package gcp builds and validates UCP GCP scopes.
package gcp

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// PlaneID identifies Radius's single GCP plane.
	PlaneID = "/planes/gcp/gcp"
	// Global is the location for project-scoped and global APIs in the prototype.
	Global = "global"
)

var scopeSegment = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Scope returns the canonical UCP scope for the given project and location.
func Scope(project, location string) (string, error) {
	if !scopeSegment.MatchString(project) || !scopeSegment.MatchString(location) {
		return "", fmt.Errorf("invalid GCP project or location")
	}
	return PlaneID + "/projects/" + project + "/locations/" + location, nil
}

// ParseScope validates the canonical project and location path and returns its values.
func ParseScope(path string) (project, location string, err error) {
	prefix, suffix, ok := strings.Cut(path, "/projects/")
	project, location, hasLocation := strings.Cut(suffix, "/locations/")
	if !ok || prefix != PlaneID || !hasLocation {
		return "", "", fmt.Errorf("expected a GCP project and location scope")
	}
	if _, err := Scope(project, location); err != nil {
		return "", "", err
	}
	return project, location, nil
}
