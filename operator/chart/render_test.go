package chart

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"text/template"

	"golang.org/x/crypto/bcrypt"
	"sigs.k8s.io/yaml"
)

const (
	release   = "bf"
	namespace = "boxfork"
)

// renderer renders the chart with values put over values.yaml, as Helm's -f
// would, and returns the objects of every template.
type renderer struct {
	name   string
	render func(t *testing.T, values string) []map[string]any
}

// renderers are the ways the chart is rendered here: always with Go's
// text/template and the Helm functions the chart uses, and also with helm
// itself where it is installed. A test checks each the same way, so the
// first cannot drift from Helm unnoticed where helm is at hand.
func renderers() []renderer {
	r := []renderer{{"text/template", renderGo}}
	if _, err := exec.LookPath("helm"); err == nil {
		r = append(r, renderer{"helm template", renderHelm})
	}
	return r
}

func renderHelm(t *testing.T, values string) []map[string]any {
	t.Helper()
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", "template", release, ".", "--namespace", namespace, "-f", file)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	return objects(t, string(out))
}

func renderGo(t *testing.T, values string) []map[string]any {
	t.Helper()
	objs, err := renderGoIn(t, values, nil)
	if err != nil {
		t.Fatal(err)
	}
	return objs
}

// renderGoIn renders the chart as Helm does in a cluster that has the
// objects of cluster, by kind and name, for the templates' lookup. Its error
// is that of a template that fails.
func renderGoIn(t *testing.T, values string, cluster map[string]map[string]any) ([]map[string]any, error) {
	t.Helper()
	var base map[string]any
	read(t, "values.yaml", &base)
	return renderGoOver(t, base, values, cluster)
}

// renderGoOver renders the chart with values put over base in place of
// values.yaml, as helm upgrade --reuse-values puts new values over those of
// the release. NOTES.txt is rendered too, as helm install renders it, and
// only its error is kept.
func renderGoOver(t *testing.T, base map[string]any, values string, cluster map[string]map[string]any) ([]map[string]any, error) {
	t.Helper()
	var over map[string]any
	if err := yaml.Unmarshal([]byte(values), &over); err != nil {
		t.Fatal(err)
	}
	var chart map[string]any
	read(t, "Chart.yaml", &chart)
	data := map[string]any{
		"Values":  merge(base, over),
		"Release": map[string]any{"Name": release, "Namespace": namespace, "Service": "Helm"},
		"Chart":   map[string]any{"Name": chart["name"], "Version": chart["version"], "AppVersion": chart["appVersion"]},
	}

	// As Helm: a missing key is nil, and a field of nil is an error.
	tpl := template.New("chart").Option("missingkey=zero")
	tpl.Funcs(funcs(tpl))
	tpl.Funcs(template.FuncMap{"lookup": func(_, kind, _, name string) map[string]any {
		if o, ok := cluster[kind+"/"+name]; ok {
			return o
		}
		return map[string]any{}
	}})
	files, err := filepath.Glob("templates/*")
	if err != nil {
		t.Fatal(err)
	}
	var docs []string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tpl.New(f).Parse(string(raw)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if strings.HasSuffix(f, ".yaml") {
			docs = append(docs, f)
		}
	}
	if err := tpl.ExecuteTemplate(io.Discard, "templates/NOTES.txt", data); err != nil {
		return nil, fmt.Errorf("templates/NOTES.txt: %w", err)
	}
	var out strings.Builder
	for _, f := range docs {
		var b strings.Builder
		if err := tpl.ExecuteTemplate(&b, f, data); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		// As Helm: a missing value is printed as nothing.
		out.WriteString("\n---\n" + strings.ReplaceAll(b.String(), "<no value>", ""))
	}
	return objects(t, out.String()), nil
}

// funcs are the Helm functions the chart's templates use, as Helm and its
// Sprig library define them.
func funcs(tpl *template.Template) template.FuncMap {
	indent := func(n int, s string) string {
		pad := strings.Repeat(" ", n)
		return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
	}
	return template.FuncMap{
		"include": func(name string, data any) (string, error) {
			var b strings.Builder
			err := tpl.ExecuteTemplate(&b, name, data)
			return b.String(), err
		},
		"toYaml": func(v any) (string, error) {
			b, err := yaml.Marshal(v)
			return strings.TrimSuffix(string(b), "\n"), err
		},
		"indent":  indent,
		"nindent": func(n int, s string) string { return "\n" + indent(n, s) },
		"quote": func(v ...any) string {
			q := make([]string, len(v))
			for i, x := range v {
				q[i] = fmt.Sprintf("%q", fmt.Sprint(x))
			}
			return strings.Join(q, " ")
		},
		"concat": func(lists ...any) []any {
			var all []any
			for _, l := range lists {
				all = append(all, asList(l)...)
			}
			return all
		},
		"list": func(v ...any) []any { return v },
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
		"append": func(l any, v any) []any {
			return append(append([]any{}, asList(l)...), v)
		},
		"kindIs": func(kind string, v any) bool {
			if v == nil {
				return kind == "invalid"
			}
			return reflect.ValueOf(v).Kind().String() == kind
		},
		"contains": func(sub, s string) bool { return strings.Contains(s, sub) },
		"join": func(sep string, l any) string {
			var parts []string
			for _, v := range asList(l) {
				parts = append(parts, fmt.Sprint(v))
			}
			return strings.Join(parts, sep)
		},
		"default": func(d any, given ...any) any {
			if len(given) == 0 || isEmpty(given[0]) {
				return d
			}
			return given[0]
		},
		// Nothing exists to look up: as helm template, which has no cluster.
		"lookup": func(...any) map[string]any { return map[string]any{} },
		"fail":   func(msg string) (string, error) { return "", errors.New(msg) },
		"sha256sum": func(s string) string {
			sum := sha256.Sum256([]byte(s))
			return hex.EncodeToString(sum[:])
		},
		// compact l: l without its empty entries.
		"compact": func(l any) []any {
			var out []any
			for _, v := range asList(l) {
				if v != nil && v != "" {
					out = append(out, v)
				}
			}
			return out
		},
		// dig "a" "b" default m: m.a.b, or default where a key is missing.
		"dig": func(args ...any) any {
			m, _ := args[len(args)-1].(map[string]any)
			def := args[len(args)-2]
			var v any = m
			for _, k := range args[:len(args)-2] {
				mm, ok := v.(map[string]any)
				if !ok {
					return def
				}
				if v, ok = mm[k.(string)]; !ok {
					return def
				}
			}
			return v
		},
		// As Helm: random letters and digits, other at each call.
		"randAlphaNum": func(n int) string {
			const abc = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
			b := make([]byte, n)
			for i := range b {
				b[i] = abc[rand.IntN(len(abc))]
			}
			return string(b)
		},
		"b64enc": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
		"b64dec": func(s string) (string, error) {
			b, err := base64.StdEncoding.DecodeString(s)
			return string(b), err
		},
		"required": func(msg string, v any) (any, error) {
			if isEmpty(v) {
				return nil, errors.New(msg)
			}
			return v, nil
		},
		"htpasswd": func(user, pass string) (string, error) {
			h, err := bcrypt.GenerateFromPassword([]byte(pass), bcrypt.DefaultCost)
			return user + ":" + string(h), err
		},
	}
}

func asList(l any) []any {
	if l == nil {
		return nil
	}
	v := reflect.ValueOf(l)
	out := make([]any, v.Len())
	for i := range out {
		out[i] = v.Index(i).Interface()
	}
	return out
}

func isEmpty(v any) bool {
	if v == nil {
		return true
	}
	r := reflect.ValueOf(v)
	switch r.Kind() {
	case reflect.String, reflect.Slice, reflect.Map:
		return r.Len() == 0
	case reflect.Bool:
		return !r.Bool()
	case reflect.Float64, reflect.Int, reflect.Int64:
		return r.IsZero()
	}
	return false
}

// merge puts over on top of base, map by map, as Helm merges values files.
func merge(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if b, ok := out[k].(map[string]any); ok {
			if o, ok := v.(map[string]any); ok {
				out[k] = merge(b, o)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func read(t *testing.T, file string, into any) {
	t.Helper()
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, into); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}

// objects splits rendered YAML into its objects.
func objects(t *testing.T, rendered string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, doc := range strings.Split(rendered, "\n---") {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("%v in\n%s", err, doc)
		}
		if len(obj) > 0 {
			out = append(out, obj)
		}
	}
	return out
}
