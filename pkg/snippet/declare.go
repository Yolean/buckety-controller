// Package snippet implements snippet templates (docs/keycloak.md,
// "Snippet templates"): JSON documents a platform provides, with
// placeholders that take values from the Buckety selecting them.
//
// A snippet is valid JSON before replacement. Placeholders live in
// JSON strings, and replacement runs on the parsed document, so a
// value can never close a string or add structure. Only values, or
// parts of string values, are replaced; object keys never are.
//
// Buckety parameter values are strings in the API. The backend
// declares which parameters snippets may use, each with a type
// (Parameter) that says which strings it accepts and which JSON
// value they render.
package snippet

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Parameter types.
const (
	TypeString     = "string"
	TypeInteger    = "integer"
	TypeNumber     = "number"
	TypeBoolean    = "boolean"
	TypeStringList = "stringList"
)

// Parameter declares one Buckety parameter that snippets may use.
// Constraints apply per type; a stringList applies its string
// constraints (enum, pattern, minLength, maxLength) to each item.
type Parameter struct {
	Type string `json:"type"`
	// Enum lists the accepted values as written (string, integer
	// and each item of a stringList).
	Enum []string `json:"enum,omitempty"`
	// Pattern is an RE2 expression, unanchored as in JSON Schema
	// (string, stringList items).
	Pattern string `json:"pattern,omitempty"`
	// MinLength and MaxLength count Unicode code points (string,
	// stringList items).
	MinLength *int `json:"minLength,omitempty"`
	MaxLength *int `json:"maxLength,omitempty"`
	// Minimum and Maximum are inclusive bounds (integer, number).
	Minimum *json.Number `json:"minimum,omitempty"`
	Maximum *json.Number `json:"maximum,omitempty"`

	re *regexp.Regexp
}

// Declarations maps parameter keys to their declaration.
type Declarations map[string]*Parameter

var (
	integerRE = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)
	numberRE  = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][-+]?[0-9]+)?$`)
)

// Compile checks every declaration and prepares its pattern. A
// constraint that its type does not take is an error, so that a
// declaration means what it says.
func (d Declarations) Compile() error {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if err := d[k].compile(); err != nil {
			return fmt.Errorf("parameters.%s: %w", k, err)
		}
	}
	return nil
}

func (p *Parameter) compile() error {
	if p == nil {
		return fmt.Errorf("empty declaration; set type")
	}
	allowed := map[string][]string{
		TypeString:     {"enum", "pattern", "minLength", "maxLength"},
		TypeStringList: {"enum", "pattern", "minLength", "maxLength"},
		TypeInteger:    {"enum", "minimum", "maximum"},
		TypeNumber:     {"minimum", "maximum"},
		TypeBoolean:    nil,
	}
	ok, known := allowed[p.Type]
	if !known {
		return fmt.Errorf("type %q is not one of string, integer, number, boolean, stringList", p.Type)
	}
	set := map[string]bool{
		"enum":      p.Enum != nil,
		"pattern":   p.Pattern != "",
		"minLength": p.MinLength != nil,
		"maxLength": p.MaxLength != nil,
		"minimum":   p.Minimum != nil,
		"maximum":   p.Maximum != nil,
	}
	for _, c := range []string{"enum", "pattern", "minLength", "maxLength", "minimum", "maximum"} {
		if set[c] && !slices.Contains(ok, c) {
			return fmt.Errorf("type %s takes no %s", p.Type, c)
		}
	}
	if p.Pattern != "" {
		re, err := regexp.Compile(p.Pattern)
		if err != nil {
			return fmt.Errorf("pattern: %w", err)
		}
		p.re = re
	}
	if p.MinLength != nil && *p.MinLength < 0 {
		return fmt.Errorf("minLength %d is negative", *p.MinLength)
	}
	if p.MaxLength != nil && *p.MaxLength < 0 {
		return fmt.Errorf("maxLength %d is negative", *p.MaxLength)
	}
	if p.MinLength != nil && p.MaxLength != nil && *p.MinLength > *p.MaxLength {
		return fmt.Errorf("minLength %d is above maxLength %d", *p.MinLength, *p.MaxLength)
	}
	switch p.Type {
	case TypeInteger:
		var lo, hi int64 = math.MinInt64, math.MaxInt64
		if p.Minimum != nil {
			v, err := parseInteger(string(*p.Minimum))
			if err != nil {
				return fmt.Errorf("minimum: %w", err)
			}
			lo = v
		}
		if p.Maximum != nil {
			v, err := parseInteger(string(*p.Maximum))
			if err != nil {
				return fmt.Errorf("maximum: %w", err)
			}
			hi = v
		}
		if lo > hi {
			return fmt.Errorf("minimum %d is above maximum %d", lo, hi)
		}
		for _, e := range p.Enum {
			if _, err := parseInteger(e); err != nil {
				return fmt.Errorf("enum value %q: %w", e, err)
			}
		}
	case TypeNumber:
		lo, hi := math.Inf(-1), math.Inf(1)
		if p.Minimum != nil {
			v, err := parseNumber(string(*p.Minimum))
			if err != nil {
				return fmt.Errorf("minimum: %w", err)
			}
			lo = v
		}
		if p.Maximum != nil {
			v, err := parseNumber(string(*p.Maximum))
			if err != nil {
				return fmt.Errorf("maximum: %w", err)
			}
			hi = v
		}
		if lo > hi {
			return fmt.Errorf("minimum %v is above maximum %v", lo, hi)
		}
	case TypeStringList:
		for _, e := range p.Enum {
			if e == "" || strings.Contains(e, ",") {
				return fmt.Errorf("enum value %q cannot be a list item: items are non-empty and hold no comma", e)
			}
		}
	}
	return nil
}

func parseInteger(s string) (int64, error) {
	if !integerRE.MatchString(s) {
		return 0, fmt.Errorf("%q is not an integer (digits with an optional leading -, no leading zeros, +, spaces or exponent)", s)
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is outside a signed 64-bit integer", s)
	}
	return v, nil
}

func parseNumber(s string) (float64, error) {
	if !numberRE.MatchString(s) {
		return 0, fmt.Errorf("%q is not a JSON number (no leading zeros, +, spaces, NaN or Infinity)", s)
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("%q is not finite as a 64-bit float", s)
	}
	return v, nil
}

// Validate reports whether value is acceptable for the declared
// parameter key. The error names the key.
func (d Declarations) Validate(key, value string) error {
	_, err := d.Value(key, value)
	return err
}

// Value returns the typed JSON value of the declared parameter key
// for value: a string, a json.Number (integer and number, written
// as given), a bool, or a []any of strings (stringList).
func (d Declarations) Value(key, value string) (any, error) {
	p, ok := d[key]
	if !ok || p == nil {
		return nil, fmt.Errorf("parameters.%s is not declared", key)
	}
	v, err := p.value(value)
	if err != nil {
		return nil, fmt.Errorf("parameters.%s: %w", key, err)
	}
	return v, nil
}

func (p *Parameter) value(s string) (any, error) {
	switch p.Type {
	case TypeString:
		if err := p.checkString(s); err != nil {
			return nil, err
		}
		return s, nil
	case TypeStringList:
		if s == "" {
			return []any{}, nil
		}
		items := strings.Split(s, ",")
		out := make([]any, 0, len(items))
		seen := make(map[string]bool, len(items))
		for i, item := range items {
			switch {
			case item == "":
				return nil, fmt.Errorf("item %d is empty; a list is comma-separated without empty entries", i)
			case strings.TrimSpace(item) != item:
				return nil, fmt.Errorf("item %d %q has surrounding whitespace; a list is comma-separated without spaces", i, item)
			case seen[item]:
				return nil, fmt.Errorf("item %q is listed twice", item)
			}
			seen[item] = true
			if err := p.checkString(item); err != nil {
				return nil, fmt.Errorf("item %d: %w", i, err)
			}
			out = append(out, item)
		}
		return out, nil
	case TypeInteger:
		v, err := parseInteger(s)
		if err != nil {
			return nil, err
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
			return nil, fmt.Errorf("%q is not one of %s", s, strings.Join(p.Enum, ", "))
		}
		if p.Minimum != nil {
			if lo, _ := parseInteger(string(*p.Minimum)); v < lo {
				return nil, fmt.Errorf("%s is below the minimum %d", s, lo)
			}
		}
		if p.Maximum != nil {
			if hi, _ := parseInteger(string(*p.Maximum)); v > hi {
				return nil, fmt.Errorf("%s is above the maximum %d", s, hi)
			}
		}
		return json.Number(s), nil
	case TypeNumber:
		v, err := parseNumber(s)
		if err != nil {
			return nil, err
		}
		if p.Minimum != nil {
			if lo, _ := parseNumber(string(*p.Minimum)); v < lo {
				return nil, fmt.Errorf("%s is below the minimum %s", s, *p.Minimum)
			}
		}
		if p.Maximum != nil {
			if hi, _ := parseNumber(string(*p.Maximum)); v > hi {
				return nil, fmt.Errorf("%s is above the maximum %s", s, *p.Maximum)
			}
		}
		return json.Number(s), nil
	case TypeBoolean:
		switch s {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return nil, fmt.Errorf("%q is not true or false", s)
	}
	return nil, fmt.Errorf("type %q is not known", p.Type)
}

func (p *Parameter) checkString(s string) error {
	if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
		return fmt.Errorf("%q is not one of %s", s, strings.Join(p.Enum, ", "))
	}
	re := p.re
	if re == nil && p.Pattern != "" {
		// A declaration that skipped Compile.
		var err error
		if re, err = regexp.Compile(p.Pattern); err != nil {
			return fmt.Errorf("pattern: %w", err)
		}
	}
	if re != nil && !re.MatchString(s) {
		return fmt.Errorf("%q does not match the pattern %s", s, p.Pattern)
	}
	n := utf8.RuneCountInString(s)
	if p.MinLength != nil && n < *p.MinLength {
		return fmt.Errorf("%q is shorter than %d characters", s, *p.MinLength)
	}
	if p.MaxLength != nil && n > *p.MaxLength {
		return fmt.Errorf("%q is longer than %d characters", s, *p.MaxLength)
	}
	return nil
}
