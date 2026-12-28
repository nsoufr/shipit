package mcp

import (
	"context"
	"encoding/json/jsontext"
	"slices"
	"strings"
	"testing"
)

const everyKeyword = `{"type":"object","description":"Everything the server enforces.","properties":{` +
	`"revision":{"type":"integer","minimum":1,"description":"A positive whole number."},` +
	`"priority":{"type":"integer","minimum":-2,"maximum":4},` +
	`"kind":{"type":"string","enum":["decision","notification"]},` +
	`"title":{"type":"string","minLength":1,"maxLength":5},` +
	`"note":{"type":"string"},` +
	`"labels":{"type":"array","items":{"type":"string","minLength":1},"minItems":1,"maxItems":2},` +
	`"anything":{"type":"array"},` +
	`"open":{"type":"object"},` +
	`"refs":{"type":"array","items":{"type":"object","properties":{"id":{"type":"string"},"version":{"type":"integer","minimum":1}},"required":["id","version"],"additionalProperties":false}}` +
	`},"required":["revision","title"],"additionalProperties":false}`

// The server refuses arguments that break the published schema of a tool,
// with what is wrong, and the tool is not called.
func TestArgumentsAreCheckedAgainstTheSchema(t *testing.T) {
	for _, tc := range []struct{ name, arguments, want string }{
		{"not an object", `[1]`, "arguments must be an object"},
		{"a string", `"revision"`, "arguments must be an object"},
		{"null", `null`, "arguments must be an object"},
		{"nothing required", `{}`, "revision is required"},
		{"second required member", `{"revision":1}`, "title is required"},
		{"unknown member", `{"revision":1,"title":"x","project_id":"p"}`, "project_id is not an argument of this tool"},
		{"unknown members are named in order", `{"zeta":1,"alpha":2,"revision":1,"title":"x"}`, "alpha is not an argument of this tool"},
		{"integer as a string", `{"revision":"1","title":"x"}`, "revision must be a whole number"},
		{"integer as null", `{"revision":null,"title":"x"}`, "revision must be a whole number"},
		{"fraction", `{"revision":1.5,"title":"x"}`, "revision must be a whole number"},
		{"fraction that is whole", `{"revision":1.0,"title":"x"}`, "revision must be a whole number"},
		{"exponent", `{"revision":1e2,"title":"x"}`, "revision must be a whole number"},
		{"negative zero", `{"revision":-0,"title":"x","priority":-0}`, "revision must be at least 1"},
		{"under the minimum", `{"revision":0,"title":"x"}`, "revision must be at least 1"},
		{"far under the minimum", `{"revision":-123456789012345678901234567890,"title":"x"}`, "revision must be at least 1"},
		{"under a negative minimum", `{"revision":1,"title":"x","priority":-3}`, "priority must be at least -2"},
		{"over the maximum", `{"revision":1,"title":"x","priority":5}`, "priority must be at most 4"},
		{"far over the maximum", `{"revision":1,"title":"x","priority":123456789012345678901234567890}`, "priority must be at most 4"},
		{"string as a number", `{"revision":1,"title":7}`, "title must be a string"},
		{"string as null", `{"revision":1,"title":"x","note":null}`, "note must be a string"},
		{"outside the enumeration", `{"revision":1,"title":"x","kind":"Decision"}`, "kind must be one of decision, notification"},
		{"too short", `{"revision":1,"title":""}`, "title must have at least 1 characters"},
		{"too long", `{"revision":1,"title":"abcdef"}`, "title must have at most 5 characters"},
		{"array as an object", `{"revision":1,"title":"x","labels":{"0":"a"}}`, "labels must be an array"},
		{"array as null", `{"revision":1,"title":"x","labels":null}`, "labels must be an array"},
		{"too few items", `{"revision":1,"title":"x","labels":[]}`, "labels must have at least 1 items"},
		{"too many items", `{"revision":1,"title":"x","labels":["a","b","c"]}`, "labels must have at most 2 items"},
		{"item of another type", `{"revision":1,"title":"x","labels":["a",2]}`, "labels[1] must be a string"},
		{"item that breaks its constraint", `{"revision":1,"title":"x","labels":[""]}`, "labels[0] must have at least 1 characters"},
		{"object as an array", `{"revision":1,"title":"x","open":[]}`, "open must be an object"},
		{"item that is no object", `{"revision":1,"title":"x","refs":[7]}`, "refs[0] must be an object"},
		{"item without a required member", `{"revision":1,"title":"x","refs":[{"id":"a","version":1},{"id":"b"}]}`, "refs[1].version is required"},
		{"item with an unknown member", `{"revision":1,"title":"x","refs":[{"id":"a","version":1,"task":"t"}]}`, "refs[0].task is not an argument of this tool"},
		{"item member under its minimum", `{"revision":1,"title":"x","refs":[{"id":"a","version":0}]}`, "refs[0].version must be at least 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			s := start(t, t.Context(), Tool{Name: "strict", InputSchema: jsontext.Value(everyKeyword), Call: func(context.Context, jsontext.Value) (Result, error) {
				called = true
				return Result{}, nil
			}})
			s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"strict","arguments":` + tc.arguments + `}}` + "\n")
			err, got := s.end()
			want := `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"Invalid arguments: ` + tc.want + `"}}`
			if err != nil || !slices.Equal(got, []string{want}) || called {
				t.Fatalf("Serve = %v, tool called %v, output\n%q\nwant\n%q", err, called, got, want)
			}
		})
	}
}

// Arguments on the edge of every constraint reach the tool as they came.
func TestArgumentsWithinTheSchemaReachTheTool(t *testing.T) {
	for _, arguments := range []string{
		`{"revision":1,"title":"x"}`,
		`{ "title" : "\u00e9\u00e9\u00e9\u00e9\u00e9", "revision" : 123456789012345678901234567890 }`,
		`{"revision":1,"title":"ééééé","priority":-2,"kind":"decision","note":"","labels":["a"],"anything":[1,"two",null,{}],"open":{"any":"member","of":[1]},"refs":[]}`,
		`{"revision":1,"title":"abcde","priority":4,"kind":"notification","labels":["a","b"],"refs":[{"id":"","version":1},{"version":2,"id":"b"}]}`,
		`{"revision":1,"title":"x","priority":-0}`,
	} {
		var received string
		s := start(t, t.Context(), Tool{Name: "strict", InputSchema: jsontext.Value(everyKeyword), Call: func(_ context.Context, arguments jsontext.Value) (Result, error) {
			received = string(arguments)
			return Result{Text: "called"}, nil
		}})
		s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"strict","arguments":` + arguments + `}}` + "\n")
		err, got := s.end()
		if err != nil || len(got) != 1 || !strings.Contains(got[0], `"text":"called"`) || received != arguments {
			t.Fatalf("Serve = %v, output %q, tool received %q, want %q", err, got, received, arguments)
		}
	}
}

// A tool cannot publish a constraint that the server does not enforce: a
// schema with anything else is neither listed nor called.
func TestSchemaBeyondWhatIsEnforcedIsAnInternalError(t *testing.T) {
	for name, schema := range map[string]string{
		"no schema":                       ``,
		"not JSON":                        `{"type":`,
		"not an object schema":            `{"type":"string"}`,
		"no type":                         `{"properties":{}}`,
		"unknown keyword":                 `{"type":"object","patternProperties":{}}`,
		"unknown keyword of a member":     `{"type":"object","properties":{"a":{"type":"string","pattern":"^a"}}}`,
		"unknown type":                    `{"type":"object","properties":{"a":{"type":"number"}}}`,
		"member without a type":           `{"type":"object","properties":{"a":{"description":"Anything."}}}`,
		"null member":                     `{"type":"object","properties":{"a":null}}`,
		"boolean schema":                  `{"type":"object","properties":{"a":true}}`,
		"schema as additional":            `{"type":"object","additionalProperties":{"type":"string"}}`,
		"object with a string keyword":    `{"type":"object","minLength":1}`,
		"object with a number keyword":    `{"type":"object","minimum":1}`,
		"object with an array keyword":    `{"type":"object","maxItems":1}`,
		"string with an object keyword":   `{"type":"object","properties":{"a":{"type":"string","required":["b"]}}}`,
		"string with a number keyword":    `{"type":"object","properties":{"a":{"type":"string","maximum":4}}}`,
		"string with an array keyword":    `{"type":"object","properties":{"a":{"type":"string","items":{"type":"string"}}}}`,
		"integer with an object keyword":  `{"type":"object","properties":{"a":{"type":"integer","additionalProperties":false}}}`,
		"integer with a string keyword":   `{"type":"object","properties":{"a":{"type":"integer","enum":["1"]}}}`,
		"integer with an array keyword":   `{"type":"object","properties":{"a":{"type":"integer","minItems":1}}}`,
		"integer with a fractional bound": `{"type":"object","properties":{"a":{"type":"integer","minimum":0.5}}}`,
		"array with an object keyword":    `{"type":"object","properties":{"a":{"type":"array","properties":{}}}}`,
		"array with a string keyword":     `{"type":"object","properties":{"a":{"type":"array","maxLength":1}}}`,
		"array with a number keyword":     `{"type":"object","properties":{"a":{"type":"array","minimum":1}}}`,
		"array of an unknown type":        `{"type":"object","properties":{"a":{"type":"array","items":{"type":"boolean"}}}}`,
		"nested unknown keyword":          `{"type":"object","properties":{"a":{"type":"array","items":{"type":"object","properties":{"b":{"type":"string","format":"uri"}}}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			called := false
			s := start(t, t.Context(), Tool{Name: "loose", InputSchema: jsontext.Value(schema), Call: func(context.Context, jsontext.Value) (Result, error) {
				called = true
				return Result{}, nil
			}})
			s.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"loose","arguments":{}}}` + "\n")
			err, got := s.end()
			if want := []string{`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"Internal error"}}`,
				`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"Internal error"}}`}; err != nil || !slices.Equal(got, want) || called {
				t.Fatalf("Serve = %v, tool called %v, output %q", err, called, got)
			}
		})
	}
}
