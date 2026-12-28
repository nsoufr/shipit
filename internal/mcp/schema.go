package mcp

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// schema is the part of JSON Schema that a tool's InputSchema may use. The
// server checks a call's arguments against all of it before it calls the
// tool, so a tool publishes no constraint that nobody enforces: a schema
// with any other keyword, or with a keyword on a type it does not apply
// to, is refused whole.
type schema struct {
	// Type is object, string, integer or array.
	Type        string `json:"type"`
	Description string `json:"description"`
	// Of an object. Without additionalProperties false, members that
	// Properties does not name are accepted unchecked.
	Properties map[string]*schema `json:"properties"`
	Required   []string           `json:"required"`
	Additional *bool              `json:"additionalProperties"`
	// Of a string. Lengths count characters.
	Enum      []string `json:"enum"`
	MinLength *int     `json:"minLength"`
	MaxLength *int     `json:"maxLength"`
	// Of an integer.
	Minimum *int64 `json:"minimum"`
	Maximum *int64 `json:"maximum"`
	// Of an array.
	Items    *schema `json:"items"`
	MinItems *int    `json:"minItems"`
	MaxItems *int    `json:"maxItems"`
}

var errSchema = errors.New("the tool's input schema uses more of JSON Schema than the server enforces")

// compile reads the schema of a tool's arguments, which are an object.
func compile(raw jsontext.Value) (*schema, error) {
	var s schema
	if json.Unmarshal(raw, &s, json.RejectUnknownMembers(true)) != nil || s.Type != "object" || !s.enforced() {
		return nil, errSchema
	}
	return &s, nil
}

// enforced reports whether every keyword of s and of the schemas in it
// applies to its type.
func (s *schema) enforced() bool {
	object := s.Properties != nil || s.Required != nil || s.Additional != nil
	text := s.Enum != nil || s.MinLength != nil || s.MaxLength != nil
	number := s.Minimum != nil || s.Maximum != nil
	list := s.Items != nil || s.MinItems != nil || s.MaxItems != nil
	switch s.Type {
	case "object":
		for _, property := range s.Properties {
			if property == nil || !property.enforced() {
				return false
			}
		}
		return !text && !number && !list
	case "string":
		return !object && !number && !list
	case "integer":
		return !object && !text && !list
	case "array":
		return !object && !text && !number && (s.Items == nil || s.Items.enforced())
	}
	return false
}

// check reports the first constraint of s that value breaks, naming the
// value by at.
func (s *schema) check(at string, value jsontext.Value) error {
	switch s.Type {
	case "object":
		var members map[string]jsontext.Value
		if value.Kind() != '{' || json.Unmarshal(value, &members) != nil {
			return fmt.Errorf("%s must be an object", at)
		}
		for _, name := range s.Required {
			if _, given := members[name]; !given {
				return fmt.Errorf("%s is required", member(at, name))
			}
		}
		for _, name := range slices.Sorted(maps.Keys(members)) {
			property, named := s.Properties[name]
			if !named && s.Additional != nil && !*s.Additional {
				return fmt.Errorf("%s is not an argument of this tool", member(at, name))
			}
			if named {
				if err := property.check(member(at, name), members[name]); err != nil {
					return err
				}
			}
		}
	case "string":
		var text string
		if value.Kind() != '"' || json.Unmarshal(value, &text) != nil {
			return fmt.Errorf("%s must be a string", at)
		}
		length := utf8.RuneCountInString(text)
		switch {
		case s.Enum != nil && !slices.Contains(s.Enum, text):
			return fmt.Errorf("%s must be one of %s", at, strings.Join(s.Enum, ", "))
		case s.MinLength != nil && length < *s.MinLength:
			return fmt.Errorf("%s must have at least %d characters", at, *s.MinLength)
		case s.MaxLength != nil && length > *s.MaxLength:
			return fmt.Errorf("%s must have at most %d characters", at, *s.MaxLength)
		}
	case "integer":
		// A JSON number without a fraction or an exponent, of any size.
		number, whole := new(big.Int).SetString(string(value), 10)
		switch {
		case value.Kind() != '0' || !whole:
			return fmt.Errorf("%s must be a whole number", at)
		case s.Minimum != nil && number.Cmp(big.NewInt(*s.Minimum)) < 0:
			return fmt.Errorf("%s must be at least %d", at, *s.Minimum)
		case s.Maximum != nil && number.Cmp(big.NewInt(*s.Maximum)) > 0:
			return fmt.Errorf("%s must be at most %d", at, *s.Maximum)
		}
	default:
		var items []jsontext.Value
		if value.Kind() != '[' || json.Unmarshal(value, &items) != nil {
			return fmt.Errorf("%s must be an array", at)
		}
		switch {
		case s.MinItems != nil && len(items) < *s.MinItems:
			return fmt.Errorf("%s must have at least %d items", at, *s.MinItems)
		case s.MaxItems != nil && len(items) > *s.MaxItems:
			return fmt.Errorf("%s must have at most %d items", at, *s.MaxItems)
		}
		for i, item := range items {
			if s.Items != nil {
				if err := s.Items.check(at+"["+strconv.Itoa(i)+"]", item); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// member names a member of the value named by at. The arguments object
// itself goes unnamed: its members are the arguments.
func member(at, name string) string {
	if at == "arguments" {
		return name
	}
	return at + "." + name
}
