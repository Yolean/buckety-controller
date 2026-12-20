package snippet

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Vars are the values placeholders resolve to.
//
//	${name}                 Name, the resolved backend resource name
//	${namespace}            Namespace of the Buckety
//	${backend.X}            Backend[X], the backend entry's defaults
//	${parameters['key']}    Parameters[key], typed by Declared[key]
//
// Parameters is the Buckety's effective parameter view; only keys in
// Declared resolve.
type Vars struct {
	Name       string
	Namespace  string
	Backend    map[string]string
	Parameters map[string]string
	Declared   Declarations
}

// Error is a placeholder or document that did not render. Path is
// the JSON path of the value ($.clients[2].redirectUris[0]),
// Placeholder the expression as written, when one is at fault.
type Error struct {
	Path        string
	Placeholder string
	Err         error
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Path != "" {
		b.WriteString(e.Path)
		b.WriteString(": ")
	}
	if e.Placeholder != "" {
		b.WriteString(e.Placeholder)
		b.WriteString(": ")
	}
	b.WriteString(e.Err.Error())
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

// Parse decodes a snippet. Numbers are kept as written
// (json.Number), objects are map[string]any, and an object with a
// key twice is an error, since JSON leaves its meaning open.
// Trailing content after the document is an error too.
func Parse(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := parseValue(dec, "$")
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, &Error{Err: errors.New("content after the JSON document")}
		}
		return nil, &Error{Err: err}
	}
	return v, nil
}

func parseValue(dec *json.Decoder, path string) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil, &Error{Path: path, Err: errors.New("unexpected end of the document")}
		}
		return nil, &Error{Path: path, Err: err}
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := map[string]any{}
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, &Error{Path: path, Err: err}
				}
				k, ok := kt.(string)
				if !ok {
					return nil, &Error{Path: path, Err: fmt.Errorf("object key %v is not a string", kt)}
				}
				if _, dup := obj[k]; dup {
					return nil, &Error{Path: path, Err: fmt.Errorf("key %q appears twice in one object", k)}
				}
				v, err := parseValue(dec, childPath(path, k))
				if err != nil {
					return nil, err
				}
				obj[k] = v
			}
			if _, err := dec.Token(); err != nil {
				return nil, &Error{Path: path, Err: err}
			}
			return obj, nil
		case '[':
			arr := []any{}
			for i := 0; dec.More(); i++ {
				v, err := parseValue(dec, indexPath(path, i))
				if err != nil {
					return nil, err
				}
				arr = append(arr, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, &Error{Path: path, Err: err}
			}
			return arr, nil
		}
		return nil, &Error{Path: path, Err: fmt.Errorf("unexpected %v", t)}
	default:
		return tok, nil
	}
}

var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func childPath(path, key string) string {
	if identRE.MatchString(key) {
		return path + "." + key
	}
	return path + "[" + strconv.Quote(key) + "]"
}

func indexPath(path string, i int) string {
	return path + "[" + strconv.Itoa(i) + "]"
}

// Render returns a copy of doc, a parsed snippet, with every
// placeholder in its string values replaced. Object keys are copied
// with $$ unescaped and never substituted: an unescaped ${ in a key
// is an error. Resolution is single pass.
func Render(doc any, v Vars) (any, error) {
	return render(doc, v, "$")
}

func render(node any, v Vars, path string) (any, error) {
	switch n := node.(type) {
	case map[string]any:
		out := make(map[string]any, len(n))
		keys := make([]string, 0, len(n))
		for k := range n {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			child := n[k]
			cp := childPath(path, k)
			key, err := unescapeKey(k)
			if err != nil {
				return nil, &Error{Path: cp, Err: err}
			}
			if _, dup := out[key]; dup {
				return nil, &Error{Path: cp, Err: fmt.Errorf("key %q appears twice in one object once $$ is unescaped", key)}
			}
			r, err := render(child, v, cp)
			if err != nil {
				return nil, err
			}
			out[key] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(n))
		for i, child := range n {
			r, err := render(child, v, indexPath(path, i))
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	case string:
		return renderString(n, v, path)
	default:
		return node, nil
	}
}

func unescapeKey(k string) (string, error) {
	if !strings.Contains(k, "$") {
		return k, nil
	}
	var b strings.Builder
	for i := 0; i < len(k); i++ {
		if k[i] == '$' && i+1 < len(k) {
			switch k[i+1] {
			case '$':
				b.WriteByte('$')
				i++
				continue
			case '{':
				return "", fmt.Errorf("object key %q holds an unescaped ${; keys are never substituted (write $${ for a literal ${)", k)
			}
		}
		b.WriteByte(k[i])
	}
	return b.String(), nil
}

// segment is a literal run or one placeholder of a string.
type segment struct {
	literal string
	expr    string // without ${ and }
	isExpr  bool
}

func scan(s string) ([]segment, error) {
	var segs []segment
	var lit strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) {
			switch s[i+1] {
			case '$':
				lit.WriteByte('$')
				i += 2
				continue
			case '{':
				end := strings.IndexByte(s[i:], '}')
				if end == -1 {
					return nil, &Error{Placeholder: s[i:], Err: errors.New("unterminated placeholder (write $${ for a literal ${)")}
				}
				if lit.Len() > 0 {
					segs = append(segs, segment{literal: lit.String()})
					lit.Reset()
				}
				segs = append(segs, segment{expr: s[i+2 : i+end], isExpr: true})
				i += end + 1
				continue
			}
		}
		lit.WriteByte(s[i])
		i++
	}
	if lit.Len() > 0 {
		segs = append(segs, segment{literal: lit.String()})
	}
	return segs, nil
}

func renderString(s string, v Vars, path string) (any, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	segs, err := scan(s)
	if err != nil {
		var se *Error
		if errors.As(err, &se) {
			se.Path = path
		}
		return nil, err
	}
	if len(segs) == 1 && segs[0].isExpr {
		// The whole string is one placeholder: its typed value.
		val, err := v.resolve(segs[0].expr)
		if err != nil {
			return nil, &Error{Path: path, Placeholder: "${" + segs[0].expr + "}", Err: err}
		}
		return val, nil
	}
	var b strings.Builder
	for _, seg := range segs {
		if !seg.isExpr {
			b.WriteString(seg.literal)
			continue
		}
		val, err := v.resolve(seg.expr)
		if err != nil {
			return nil, &Error{Path: path, Placeholder: "${" + seg.expr + "}", Err: err}
		}
		text, err := asText(val)
		if err != nil {
			return nil, &Error{Path: path, Placeholder: "${" + seg.expr + "}", Err: err}
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// Interpolate renders s as text, every placeholder interpolated: a
// value that is only text, such as a BucketyAccess parameter. A
// stringList placeholder is an error here, as inside any longer
// string.
func Interpolate(s string, v Vars) (string, error) {
	segs, err := scan(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, seg := range segs {
		if !seg.isExpr {
			b.WriteString(seg.literal)
			continue
		}
		val, err := v.resolve(seg.expr)
		if err != nil {
			return "", &Error{Placeholder: "${" + seg.expr + "}", Err: err}
		}
		text, err := asText(val)
		if err != nil {
			return "", &Error{Placeholder: "${" + seg.expr + "}", Err: err}
		}
		b.WriteString(text)
	}
	return b.String(), nil
}

// CheckSyntax reports whether every placeholder in s is one of the
// supported forms, without resolving any: for values validated
// before the inputs are known.
func CheckSyntax(s string) error {
	segs, err := scan(s)
	if err != nil {
		return err
	}
	for _, seg := range segs {
		if !seg.isExpr {
			continue
		}
		switch {
		case seg.expr == "name", seg.expr == "namespace",
			backendRE.MatchString(seg.expr), parametersRE.MatchString(seg.expr):
		default:
			return &Error{Placeholder: "${" + seg.expr + "}", Err: errors.New(supported)}
		}
	}
	return nil
}

func asText(val any) (string, error) {
	switch t := val.(type) {
	case string:
		return t, nil
	case json.Number:
		return string(t), nil
	case bool:
		return strconv.FormatBool(t), nil
	case []any:
		return "", errors.New("a stringList renders a JSON array, so it must be the whole string value, not part of a longer string")
	}
	return "", fmt.Errorf("value of type %T cannot be interpolated", val)
}

var (
	backendRE    = regexp.MustCompile(`^backend\.([A-Za-z][A-Za-z0-9_-]*)$`)
	parametersRE = regexp.MustCompile(`^parameters\['([^']+)'\]$`)
)

const supported = "unknown placeholder; snippets support ${name}, ${namespace}, ${backend.X} and ${parameters['key']}, and $${ for a literal ${"

func (v Vars) resolve(expr string) (any, error) {
	switch expr {
	case "name":
		if v.Name == "" {
			return nil, errors.New("no resolved name")
		}
		return v.Name, nil
	case "namespace":
		if v.Namespace == "" {
			return nil, errors.New("no namespace")
		}
		return v.Namespace, nil
	}
	if m := backendRE.FindStringSubmatch(expr); m != nil {
		val, ok := v.Backend[m[1]]
		if !ok {
			return nil, fmt.Errorf("no key %q in the backend's defaults map", m[1])
		}
		return val, nil
	}
	if m := parametersRE.FindStringSubmatch(expr); m != nil {
		key := m[1]
		if _, ok := v.Declared[key]; !ok {
			return nil, fmt.Errorf("parameter %q is not declared in the backend's snippets.parameters", key)
		}
		raw, ok := v.Parameters[key]
		if !ok {
			return nil, fmt.Errorf("parameter %q has no value: set it in spec.parameters or as a backend parameter default", key)
		}
		return v.Declared.Value(key, raw)
	}
	return nil, errors.New(supported)
}
