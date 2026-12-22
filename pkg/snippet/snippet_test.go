package snippet

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func num(s string) *json.Number { n := json.Number(s); return &n }

func testDecl(t *testing.T) Declarations {
	t.Helper()
	d := Declarations{
		"passwordMinLength": {Type: TypeInteger, Minimum: num("8"), Maximum: num("128")},
		"loginTheme":        {Type: TypeString, Enum: []string{"keycloak", "site"}},
		"displayName":       {Type: TypeString, MaxLength: ptr(64), Pattern: `^[^<>]*$`},
		"registration":      {Type: TypeBoolean},
		"ratio":             {Type: TypeNumber, Minimum: num("0"), Maximum: num("1")},
		"hosts":             {Type: TypeStringList, Pattern: `^https://[a-z0-9.-]+$`},
	}
	if err := d.Compile(); err != nil {
		t.Fatal(err)
	}
	return d
}

func vars(t *testing.T, params map[string]string) Vars {
	return Vars{
		Name:       "tenant1-shop",
		Namespace:  "tenant1",
		Backend:    map[string]string{"zone": "eu"},
		Parameters: params,
		Declared:   testDecl(t),
	}
}

func renderJSON(t *testing.T, snippet string, v Vars) (string, error) {
	t.Helper()
	doc, err := Parse([]byte(snippet))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	out, err := Render(doc, v)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), nil
}

func TestRenderTyped(t *testing.T) {
	v := vars(t, map[string]string{
		"passwordMinLength": "12",
		"loginTheme":        "site",
		"displayName":       `Shop "1"}, \`,
		"registration":      "true",
		"ratio":             "0.50",
		"hosts":             "https://a.example.com,https://b.example.com",
	})
	for _, c := range []struct{ name, in, want string }{
		{"name", `{"realm":"${name}"}`, `{"realm":"tenant1-shop"}`},
		{"namespace and backend", `{"a":"${namespace}.${backend.zone}"}`, `{"a":"tenant1.eu"}`},
		{"integer typed", `{"n":"${parameters['passwordMinLength']}"}`, `{"n":12}`},
		{"boolean typed", `{"b":"${parameters['registration']}"}`, `{"b":true}`},
		{"number as written", `{"r":"${parameters['ratio']}"}`, `{"r":0.50}`},
		{"string typed", `{"t":"${parameters['loginTheme']}"}`, `{"t":"site"}`},
		{"stringList whole value", `{"u":"${parameters['hosts']}"}`, `{"u":["https://a.example.com","https://b.example.com"]}`},
		{"interpolated integer", `{"p":"length(${parameters['passwordMinLength']}) and digits(1)"}`, `{"p":"length(12) and digits(1)"}`},
		{"interpolated boolean", `{"p":"x${parameters['registration']}"}`, `{"p":"xtrue"}`},
		{"escape", `{"name":"$${client_account}","v":"$${vault.smtp_password}","d":"$$"}`, `{"d":"$","name":"${client_account}","v":"${vault.smtp_password}"}`},
		{"lone dollar literal", `{"a":"cost $5 $"}`, `{"a":"cost $5 $"}`},
		{"nested arrays", `{"clients":[{"redirectUris":["https://${name}.example.com/*"]}]}`, `{"clients":[{"redirectUris":["https://tenant1-shop.example.com/*"]}]}`},
		{"value cannot inject", `{"d":"${parameters['displayName']}"}`, `{"d":"Shop \"1\"}, \\"}`},
		{"other scalars untouched", `{"a":1.0e3,"b":null,"c":false}`, `{"a":1.0e3,"b":null,"c":false}`},
		{"key with escaped dollar", `{"$${x}":"y"}`, `{"${x}":"y"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := renderJSON(t, c.in, v)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("got  %s\nwant %s", got, c.want)
			}
		})
	}
}

func TestRenderSinglePass(t *testing.T) {
	d := Declarations{"s": {Type: TypeString}}
	v := Vars{Name: "n", Parameters: map[string]string{"s": "${name}"}, Declared: d}
	got, err := renderJSON(t, `{"a":"${parameters['s']}","b":"x-${parameters['s']}"}`, v)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"a":"${name}","b":"x-${name}"}`; got != want {
		t.Errorf("got %s want %s", got, want)
	}
}

func TestRenderErrors(t *testing.T) {
	v := vars(t, map[string]string{"hosts": "https://a.example.com", "passwordMinLength": "7"})
	for _, c := range []struct{ name, in, want string }{
		{"undeclared parameter", `{"a":"${parameters['nope']}"}`, `$.a: ${parameters['nope']}: parameter "nope" is not declared`},
		{"declared without value", `{"a":"${parameters['loginTheme']}"}`, `$.a: ${parameters['loginTheme']}: parameter "loginTheme" has no value`},
		{"invalid value", `{"a":"${parameters['passwordMinLength']}"}`, `below the minimum 8`},
		{"missing backend default", `{"clients":[{"x":1},{"x":2},{"redirectUris":["${backend.nope}"]}]}`, `$.clients[2].redirectUris[0]: ${backend.nope}: no key "nope"`},
		{"unknown expression", `{"name":"${client_account}"}`, `$.name: ${client_account}: unknown placeholder`},
		{"label not offered", `{"a":"${label['x']}"}`, `unknown placeholder`},
		{"unterminated", `{"a":"${name"}`, `$.a: ${name: unterminated placeholder`},
		{"stringList interpolated", `{"a":"x,${parameters['hosts']}"}`, `must be the whole string value`},
		{"placeholder in key", `{"${name}":"x"}`, `keys are never substituted`},
		{"path quoting", `{"a b":{"c":"${nope}"}}`, `$["a b"].c: ${nope}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := renderJSON(t, c.in, v)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
		})
	}
}

func TestParse(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"duplicate key", `{"a":1,"a":2}`, `key "a" appears twice`},
		{"nested duplicate", `{"x":[{"a":1,"b":{"c":1,"c":1}}]}`, `$.x[0].b: key "c" appears twice`},
		{"trailing content", `{"a":1} {}`, `content after the JSON document`},
		{"not json", `{"a":`, `unexpected end`},
		{"placeholder outside string is not JSON", `{"a":${name}}`, `invalid character`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse([]byte(c.in))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want an error containing %q", err, c.want)
			}
		})
	}
	doc, err := Parse([]byte(`{"n": 1.50, "s": "${name}"}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.(map[string]any)["n"]; got != json.Number("1.50") {
		t.Errorf("number not kept as written: %#v", got)
	}
}

func TestValidate(t *testing.T) {
	d := testDecl(t)
	for _, c := range []struct {
		key, value string
		ok         bool
	}{
		{"passwordMinLength", "8", true},
		{"passwordMinLength", "128", true},
		{"passwordMinLength", "129", false},
		{"passwordMinLength", "7", false},
		{"passwordMinLength", "012", false},
		{"passwordMinLength", "+12", false},
		{"passwordMinLength", " 12", false},
		{"passwordMinLength", "1e1", false},
		{"passwordMinLength", "99999999999999999999", false},
		{"loginTheme", "site", true},
		{"loginTheme", "other", false},
		{"displayName", "Shop", true},
		{"displayName", "<b>", false},
		{"displayName", strings.Repeat("å", 64), true},
		{"displayName", strings.Repeat("å", 65), false},
		{"registration", "true", true},
		{"registration", "True", false},
		{"registration", "1", false},
		{"ratio", "0.5", true},
		{"ratio", "1e-1", true},
		{"ratio", "NaN", false},
		{"ratio", "Infinity", false},
		{"ratio", "1.5", false},
		{"ratio", ".5", false},
		{"hosts", "https://a.example.com", true},
		{"hosts", "", true},
		{"hosts", "https://a.example.com,https://b.example.com", true},
		{"hosts", "https://a.example.com, https://b.example.com", false},
		{"hosts", "https://a.example.com,,https://b.example.com", false},
		{"hosts", "https://a.example.com,https://a.example.com", false},
		{"hosts", "http://a.example.com", false},
		{"undeclared", "x", false},
	} {
		err := d.Validate(c.key, c.value)
		if (err == nil) != c.ok {
			t.Errorf("%s=%q: err %v, want ok=%v", c.key, c.value, err, c.ok)
		}
		if err != nil && !strings.Contains(err.Error(), c.key) {
			t.Errorf("%s=%q: error %q does not name the key", c.key, c.value, err)
		}
	}
}

func TestCompile(t *testing.T) {
	for _, c := range []struct {
		name string
		p    *Parameter
		want string
	}{
		{"unknown type", &Parameter{Type: "object"}, `type "object" is not one of`},
		{"no type", &Parameter{}, `type "" is not one of`},
		{"pattern on integer", &Parameter{Type: TypeInteger, Pattern: "x"}, "takes no pattern"},
		{"minimum on string", &Parameter{Type: TypeString, Minimum: num("1")}, "takes no minimum"},
		{"enum on boolean", &Parameter{Type: TypeBoolean, Enum: []string{"true"}}, "takes no enum"},
		{"enum on number", &Parameter{Type: TypeNumber, Enum: []string{"1"}}, "takes no enum"},
		{"bad pattern", &Parameter{Type: TypeString, Pattern: "("}, "pattern"},
		{"min above max", &Parameter{Type: TypeInteger, Minimum: num("5"), Maximum: num("4")}, "above maximum"},
		{"integer bound not integer", &Parameter{Type: TypeInteger, Minimum: num("1.5")}, "not an integer"},
		{"integer enum not integer", &Parameter{Type: TypeInteger, Enum: []string{"x"}}, "not an integer"},
		{"lengths crossed", &Parameter{Type: TypeString, MinLength: ptr(3), MaxLength: ptr(2)}, "above maxLength"},
		{"list enum with comma", &Parameter{Type: TypeStringList, Enum: []string{"a,b"}}, "cannot be a list item"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := Declarations{"k": c.p}.Compile()
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "parameters.k") {
				t.Fatalf("got %v, want an error naming parameters.k containing %q", err, c.want)
			}
		})
	}
}

func TestInterpolate(t *testing.T) {
	v := vars(t, map[string]string{"passwordMinLength": "12", "hosts": "https://a.example.com"})
	got, err := Interpolate("${name}-openid-${parameters['passwordMinLength']}$$", v)
	if err != nil {
		t.Fatal(err)
	}
	if got != "tenant1-shop-openid-12$" {
		t.Errorf("got %q", got)
	}
	if _, err := Interpolate("${parameters['hosts']}", v); err == nil {
		t.Error("a stringList interpolated as text must fail")
	}
	if err := CheckSyntax("${name}-${parameters['x']}-${backend.y}-${namespace}"); err != nil {
		t.Error(err)
	}
	if err := CheckSyntax("${label['x']}"); err == nil {
		t.Error("labels are not offered")
	}
}

func TestMergeTopLevel(t *testing.T) {
	parse := func(s string) map[string]any {
		t.Helper()
		doc, err := Parse([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return doc.(map[string]any)
	}
	dst := map[string]any{}
	MergeTopLevel(dst, parse(`{"realm":"x","enabled":true,"clients":[{"clientId":"a"}],"attributes":{"a":"1","b":"2"},"smtpServer":{"host":"h"},"roles":{"realm":[]},"x":[1]}`))
	MergeTopLevel(dst, parse(`{"enabled":false,"clients":[{"clientId":"b"}],"attributes":{"c":"3"},"smtpServer":null,"roles":[1],"x":{"y":1},"new":"n"}`))
	want := parse(`{"realm":"x","enabled":false,"clients":[{"clientId":"a"},{"clientId":"b"}],"attributes":{"c":"3"},"smtpServer":null,"roles":[1],"x":{"y":1},"new":"n"}`)
	if !reflect.DeepEqual(dst, want) {
		a, _ := json.Marshal(dst)
		b, _ := json.Marshal(want)
		t.Errorf("got  %s\nwant %s", a, b)
	}
	// Appending never aliases the first snippet's array.
	first := parse(`{"l":[1]}`)
	out := map[string]any{}
	MergeTopLevel(out, first)
	MergeTopLevel(out, parse(`{"l":[2]}`))
	if len(first["l"].([]any)) != 1 {
		t.Error("merge modified a source array")
	}
}
