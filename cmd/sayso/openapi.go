package main

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/alternayte/sayso/internal/app"
	"github.com/alternayte/sayso/internal/runner"
)

func openapiCmd() *cobra.Command {
	var doc string
	c := &cobra.Command{Use: "openapi", Short: "Print the OpenAPI document", Hidden: true, RunE: func(c *cobra.Command, _ []string) error {
		var b []byte
		var err error
		switch doc {
		case "api":
			b, err = app.OpenAPI()
		case "runner":
			b, err = runner.OpenAPI()
		case "service":
			b, err = serviceDoc()
		case "result":
			b, err = resultSchema()
		case "case":
			b, err = caseSchema()
		default:
			return fmt.Errorf("--doc: use api, runner, service, result or case")
		}
		if err != nil {
			return err
		}
		_, err = c.OutOrStdout().Write(append(b, '\n'))
		return err
	}}
	c.Flags().StringVar(&doc, "doc", "api", "api, runner, service (the operations of a service key), result (the JSON Schema of result.json) or case (the export case file, §15.4)")
	return c
}

// serviceDoc is the part of the API document that a service key can call.
// A program that calls Sayso compares its client with this file.
func serviceDoc() ([]byte, error) {
	raw, err := app.OpenAPI()
	if err != nil {
		return nil, err
	}
	var doc struct {
		OpenAPI    string                    `json:"openapi"`
		Info       map[string]any            `json:"info"`
		Paths      map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	const prefix = "#/components/schemas/"
	paths, schemas := map[string]any{}, map[string]any{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if s, ok := val.(string); ok && k == "$ref" && strings.HasPrefix(s, prefix) {
					name := strings.TrimPrefix(s, prefix)
					if _, seen := schemas[name]; !seen {
						schemas[name] = doc.Components.Schemas[name]
						walk(schemas[name])
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for p, ops := range doc.Paths {
		if strings.Contains(p, "/service/") {
			paths[p] = ops
			walk(map[string]any(ops))
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("the API document has no service operations")
	}
	return json.MarshalIndent(map[string]any{"openapi": doc.OpenAPI, "info": doc.Info, "paths": paths, "components": map[string]any{"schemas": schemas}}, "", "  ")
}

// resultSchema turns the Result schema of the runner API into a standalone
// JSON Schema with its referenced schemas under $defs (Appendix C).
func resultSchema() ([]byte, error) {
	raw, err := runner.OpenAPI()
	if err != nil {
		return nil, err
	}
	return standalone(raw, "Result", "https://sayso.dev/schemas/result.schema.json", "Sayso agent run result")
}

// caseSchema is the JSON Schema of the export case file (§15.4).
func caseSchema() ([]byte, error) {
	raw, err := app.OpenAPI()
	if err != nil {
		return nil, err
	}
	return standalone(raw, "CaseFile", "https://sayso.dev/schemas/case.schema.json", "Sayso steering case")
}

// standalone turns one schema of an OpenAPI document into a JSON Schema
// with its referenced schemas under $defs.
func standalone(raw []byte, rootName, id, title string) ([]byte, error) {
	var doc struct {
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	all := doc.Components.Schemas
	defs := map[string]any{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if k == "$ref" {
					if s, ok := val.(string); ok {
						name := strings.TrimPrefix(s, "#/components/schemas/")
						x[k] = "#/$defs/" + name
						if _, seen := defs[name]; !seen {
							defs[name] = all[name]
							walk(all[name])
						}
					}
					continue
				}
				walk(val)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	root := all[rootName]
	if root == nil {
		return nil, fmt.Errorf("the API document has no %s schema", rootName)
	}
	walk(root)
	out := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "$id": id, "title": title}
	for k, v := range root {
		out[k] = v
	}
	out["$defs"] = defs
	return json.MarshalIndent(out, "", "  ")
}
