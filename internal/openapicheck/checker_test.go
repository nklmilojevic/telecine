package openapicheck_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/nklmilojevic/telecine/internal/openapicheck"
)

func TestValidateResponse_ChainedAndCyclicRefs(t *testing.T) {
	specJSON := `{
		"openapi": "3.0.3",
		"paths": {
			"/chained": {
				"get": {
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {"$ref": "#/components/schemas/AliasA"}
								}
							}
						}
					}
				}
			},
			"/nullable-chained": {
				"get": {
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {"$ref": "#/components/schemas/NullableAliasA"}
								}
							}
						}
					}
				}
			},
			"/cyclic": {
				"get": {
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {"$ref": "#/components/schemas/CycleA"}
								}
							}
						}
					}
				}
			},
			"/recursive-combinator": {
				"get": {
					"responses": {
						"200": {
							"description": "ok",
							"content": {
								"application/json": {
									"schema": {"$ref": "#/components/schemas/RecA"}
								}
							}
						}
					}
				}
			}
		},
		"components": {
			"schemas": {
				"AliasA": {"$ref": "#/components/schemas/AliasB"},
				"AliasB": {"$ref": "#/components/schemas/ConcreteC"},
				"ConcreteC": {
					"type": "object",
					"required": ["id"],
					"additionalProperties": false,
					"properties": {
						"id": {"type": "integer"}
					}
				},
				"NullableAliasA": {"$ref": "#/components/schemas/NullableAliasB"},
				"NullableAliasB": {
					"$ref": "#/components/schemas/ConcreteString",
					"nullable": true
				},
				"ConcreteString": {"type": "string"},
				"CycleA": {"$ref": "#/components/schemas/CycleB"},
				"CycleB": {"$ref": "#/components/schemas/CycleA"},
				"RecA": {
					"allOf": [
						{"$ref": "#/components/schemas/RecB"},
						{"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}}}
					]
				},
				"RecB": {"$ref": "#/components/schemas/RecA"}
			}
		}
	}`

	spec, err := openapicheck.Parse([]byte(specJSON))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}

	// Valid payload against chained A -> B -> C passes.
	if err := spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/chained",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{"id": 42}`),
	}); err != nil {
		t.Fatalf("expected valid payload against chained ref to pass, got: %v", err)
	}

	// Invalid payload against chained A -> B -> C must be rejected (not silently ignored).
	err = spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/chained",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{"id": "not-an-integer"}`),
	})
	if err == nil {
		t.Fatal("expected invalid payload against chained ref A -> B -> C to fail validation")
	}

	// Missing required property on chained A -> B -> C must also be rejected.
	err = spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/chained",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{}`),
	})
	if err == nil {
		t.Fatal("expected missing required field on chained ref A -> B -> C to fail validation")
	}

	// Nullable propagates across chained refs.
	if err := spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/nullable-chained",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`null`),
	}); err != nil {
		t.Fatalf("expected null to pass nullable chained ref, got: %v", err)
	}

	// Direct ref cycle CycleA -> CycleB -> CycleA terminates with a cyclic ref error.
	err = spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/cyclic",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{}`),
	})
	if err == nil || !strings.Contains(err.Error(), "cyclic schema $ref") {
		t.Fatalf("expected cyclic schema $ref error, got: %v", err)
	}

	// Recursive combinator schema RecA -> allOf[RecB -> RecA, {name: string}] terminates safely and still enforces concrete branches.
	if err := spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/recursive-combinator",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{"name": "ok"}`),
	}); err != nil {
		t.Fatalf("expected valid payload against recursive combinator to pass, got: %v", err)
	}
	if err := spec.ValidateResponse(openapicheck.HTTPResponse{
		Method:      http.MethodGet,
		Path:        "/recursive-combinator",
		StatusCode:  http.StatusOK,
		ContentType: "application/json",
		Body:        []byte(`{"name": 123}`),
	}); err == nil {
		t.Fatal("expected invalid payload against recursive combinator concrete branch to fail")
	}
}
