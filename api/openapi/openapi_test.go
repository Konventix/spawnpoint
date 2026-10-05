/*
Copyright 2026.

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

package openapi

import (
	"context"
	"fmt"
	"maps"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func load(t *testing.T, data []byte) *openapi3.T {
	t.Helper()
	doc, err := openapi3.NewLoader().LoadFromData(data)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return doc
}

// validate checks the document against the OpenAPI 3.0 rules, including every example against
// its schema. kin-openapi validates schema, media type and parameter examples itself but not
// header examples, so those are checked here.
func validate(doc *openapi3.T) error {
	if err := doc.Validate(context.Background(), openapi3.EnableExamplesValidation()); err != nil {
		return err
	}
	headers := map[string]*openapi3.HeaderRef{}
	maps.Copy(headers, doc.Components.Headers)
	addResponseHeaders := func(prefix string, responses map[string]*openapi3.ResponseRef) {
		for code, r := range responses {
			for name, h := range r.Value.Headers {
				headers[prefix+" "+code+" "+name] = h
			}
		}
	}
	addResponseHeaders("components", doc.Components.Responses)
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			addResponseHeaders(method+" "+path, op.Responses.Map())
		}
	}
	for name, h := range headers {
		if h.Value.Example == nil || h.Value.Schema == nil {
			continue
		}
		if err := h.Value.Schema.Value.VisitJSON(h.Value.Example); err != nil {
			return fmt.Errorf("header %s: invalid example: %w", name, err)
		}
	}
	return nil
}

func TestContracts(t *testing.T) {
	for name, data := range map[string][]byte{"spawnpoint.yaml": Spawnpoint, "internal.yaml": Internal} {
		t.Run(name, func(t *testing.T) {
			doc := load(t, data)
			if doc.OpenAPI != "3.0.3" {
				t.Errorf("openapi version = %q, want 3.0.3", doc.OpenAPI)
			}
			if err := validate(doc); err != nil {
				t.Fatalf("validate: %v", err)
			}
			for path, item := range doc.Paths.Map() {
				for method, op := range item.Operations() {
					if op.OperationID == "" || len(op.Tags) == 0 {
						t.Errorf("%s %s: operationId and tags are required", method, path)
					}
				}
			}
		})
	}
}

func TestWebhookReferencesEventSchema(t *testing.T) {
	doc := load(t, Spawnpoint)
	if _, ok := doc.Extensions["x-webhooks"]; !ok {
		t.Fatal("x-webhooks extension missing")
	}
	if doc.Components.Schemas["Event"] == nil {
		t.Fatal("components.schemas.Event missing")
	}
}

// TestSecurity checks that every operation of the public API states its authorization explicitly:
// the health probes are public, everything else requires exactly one scope of the Authentik
// OAuth2 scheme. There is no global default, so a new operation without security fails here.
func TestSecurity(t *testing.T) {
	doc := load(t, Spawnpoint)
	if len(doc.Security) != 0 {
		t.Errorf("global security must be empty, every operation declares its own")
	}
	scheme := doc.Components.SecuritySchemes["authentik"]
	if scheme == nil || scheme.Value.Type != "oauth2" || scheme.Value.Flows == nil ||
		scheme.Value.Flows.ClientCredentials == nil {
		t.Fatal("components.securitySchemes.authentik must be an oauth2 clientCredentials scheme")
	}
	if len(doc.Components.SecuritySchemes) != 1 {
		t.Errorf("only the authentik security scheme is expected, got %d", len(doc.Components.SecuritySchemes))
	}
	scopes := scheme.Value.Flows.ClientCredentials.Scopes
	public := map[string]bool{"getHealthz": true, "getReadyz": true}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			name := method + " " + path
			if op.Security == nil {
				t.Errorf("%s: security must be declared on the operation", name)
				continue
			}
			reqs := *op.Security
			if public[op.OperationID] {
				if len(reqs) != 0 {
					t.Errorf("%s: health endpoints must have security: []", name)
				}
				continue
			}
			if len(reqs) != 1 || len(reqs[0]) != 1 || len(reqs[0]["authentik"]) != 1 {
				t.Errorf("%s: want exactly one authentik scope, got %v", name, reqs)
				continue
			}
			if scope := reqs[0]["authentik"][0]; scopes[scope] == "" {
				t.Errorf("%s: scope %q is not defined in the authentik scheme", name, scope)
			}
			if op.Responses.Value("403") == nil {
				t.Errorf("%s: secured operation must document 403 (insufficient-scope)", name)
			}
		}
	}
}

// TestInvalidExampleIsRejected guards against example validation being silently disabled.
func TestInvalidExampleIsRejected(t *testing.T) {
	const head = "openapi: 3.0.3\ninfo: {title: t, version: \"1\"}\npaths: {}\ncomponents:\n"
	for name, components := range map[string]string{
		"schema": `
  schemas:
    LeaseId:
      type: string
      pattern: '^lease-[0-9a-f]{16}$'
      example: not-a-lease
`,
		"header": `
  headers:
    RetryAfter:
      schema: {type: integer}
      example: soon
`,
	} {
		t.Run(name, func(t *testing.T) {
			if err := validate(load(t, []byte(head+components))); err == nil {
				t.Fatal("expected an invalid example to fail validation")
			}
		})
	}
}
