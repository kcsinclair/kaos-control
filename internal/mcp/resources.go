// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

const (
	// ArtifactResourceScheme is the URI scheme for kaos-control MCP resources.
	ArtifactResourceScheme = "kaos-control"

	// ArtifactResourceTemplateURI is advertised by resources/templates/list (FR-22).
	ArtifactResourceTemplateURI = "kaos-control://{project}/artifact/{path}"

	// ArtifactResourceMimeType is the MIME type for markdown artifacts.
	ArtifactResourceMimeType = "text/markdown"
)

// ParseArtifactResourceURI strictly parses and validates a resource URI of the
// form `kaos-control://{project}/artifact/{path}` (FR-22).
//
// It rejects non-kaos-control schemes, missing project or artifact path,
// absolute paths, null bytes, and any `..` traversal segments (both raw and
// percent-decoded). The backend additionally validates the path through
// internal/sandbox.Resolve to prevent symlink escapes.
func ParseArtifactResourceURI(rawURI string) (project string, relPath string, err error) {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" {
		return "", "", fmt.Errorf("%w: resource uri is required", ErrValidation)
	}
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", "", fmt.Errorf("%w: invalid resource uri %q: %v", ErrValidation, rawURI, err)
	}
	if u.Scheme != ArtifactResourceScheme {
		return "", "", fmt.Errorf("%w: unsupported resource scheme %q (expected %q)", ErrValidation, u.Scheme, ArtifactResourceScheme)
	}
	project = strings.TrimSpace(u.Host)
	if project == "" {
		return "", "", fmt.Errorf("%w: resource uri missing project host", ErrValidation)
	}

	const prefix = "/artifact/"
	if !strings.HasPrefix(u.Path, prefix) {
		return "", "", fmt.Errorf("%w: resource uri path must start with %q", ErrValidation, prefix)
	}

	// Check both decoded u.Path and raw path for traversal attempts (%2e%2e or ..).
	relPath = strings.TrimPrefix(u.Path, prefix)
	if relPath == "" {
		return "", "", fmt.Errorf("%w: resource uri missing artifact path", ErrValidation)
	}
	if strings.ContainsRune(relPath, '\x00') || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, `\`) {
		return "", "", fmt.Errorf("%w: invalid artifact path %q", ErrPathSecurity, relPath)
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." {
			return "", "", fmt.Errorf("%w: path traversal rejected in resource uri %q", ErrPathSecurity, rawURI)
		}
	}
	if u.RawPath != "" {
		rawRel := strings.TrimPrefix(u.RawPath, prefix)
		lowerRaw := strings.ToLower(rawRel)
		if strings.Contains(lowerRaw, "%2e%2e") || strings.Contains(lowerRaw, "..") {
			return "", "", fmt.Errorf("%w: encoded path traversal rejected in resource uri %q", ErrPathSecurity, rawURI)
		}
	}
	return project, relPath, nil
}

func (s *Server) handleResourcesTemplatesList() map[string]any {
	return map[string]any{
		"resourceTemplates": []ResourceTemplate{
			{
				URITemplate: ArtifactResourceTemplateURI,
				Name:        "Project Artifact",
				Description: "Read exact current on-disk markdown content for any artifact inside a kaos-control project.",
				MimeType:    ArtifactResourceMimeType,
			},
		},
	}
}

func (s *Server) handleResourcesList(ctx context.Context, caller CallerContext) (map[string]any, *RPCError) {
	if caller.BoundProject == "" || s.backend == nil {
		return map[string]any{"resources": []Resource{}}, nil
	}
	resources, err := s.backend.ListArtifactResources(ctx, caller.BoundProject, 200)
	if err != nil {
		return nil, &RPCError{Code: ErrCodeInternal, Message: err.Error()}
	}
	if resources == nil {
		resources = []Resource{}
	}
	return map[string]any{"resources": resources}, nil
}

func (s *Server) handleResourcesRead(ctx context.Context, _ CallerContext, rawParams json.RawMessage) (map[string]any, *RPCError) {
	var params struct {
		URI string `json:"uri"`
	}
	if len(rawParams) == 0 {
		return nil, &RPCError{Code: ErrCodeInvalidParams, Message: "params.uri is required"}
	}
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return nil, &RPCError{Code: ErrCodeInvalidParams, Message: "invalid params: " + err.Error()}
	}
	project, relPath, err := ParseArtifactResourceURI(params.URI)
	if err != nil {
		return nil, &RPCError{Code: ErrCodeInvalidParams, Message: err.Error()}
	}
	if s.backend == nil {
		return nil, &RPCError{Code: ErrCodeInternal, Message: "mcp backend not configured"}
	}
	data, err := s.backend.ReadArtifactRaw(ctx, project, relPath)
	if err != nil {
		return nil, &RPCError{Code: ErrCodeInvalidParams, Message: err.Error()}
	}
	return map[string]any{
		"contents": []ResourceContents{
			{
				URI:      params.URI,
				MimeType: ArtifactResourceMimeType,
				Text:     string(data),
			},
		},
	}, nil
}
