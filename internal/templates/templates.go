// Package templates holds the documents a new doc set starts with, per kind. They are
// built into the binary, so a template is named by kind and docver version
// ("project@0.1.0"); a template repo (design/_templates) can replace them later.
package templates

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"text/template"
)

//go:embed project fix
var files embed.FS

// Kinds are the kinds of doc set, each a directory of templates.
var Kinds = []string{"project", "fix"}

type Data struct {
	Title  string
	Slug   string
	Kind   string
	Design []int
	Devlog []int
}

var funcs = template.FuncMap{
	// quote makes a YAML-safe scalar (a JSON string is valid YAML).
	"quote": func(s string) string {
		b, _ := json.Marshal(s)
		return string(b)
	},
	"join": func(xs []int) string {
		s := make([]string, len(xs))
		for i, x := range xs {
			s[i] = strconv.Itoa(x)
		}
		return strings.Join(s, ", ")
	},
}

// Render returns the kind's documents (path → content), rendered with d.
func Render(kind string, d Data) (map[string]string, error) {
	var names []string
	err := fs.WalkDir(files, kind, func(n string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(n, ".md") {
			names = append(names, n)
		}
		return err
	})
	if err != nil || len(names) == 0 {
		return nil, fmt.Errorf("no templates for kind %q", kind)
	}
	sort.Strings(names)
	out := map[string]string{}
	for _, n := range names {
		b, err := files.ReadFile(n)
		if err != nil {
			return nil, err
		}
		t, err := template.New(n).Funcs(funcs).Option("missingkey=error").Parse(string(b))
		if err != nil {
			return nil, fmt.Errorf("template %s: %w", n, err)
		}
		var buf bytes.Buffer
		if err := t.Execute(&buf, d); err != nil {
			return nil, fmt.Errorf("template %s: %w", n, err)
		}
		out[strings.TrimPrefix(n, kind+"/")] = buf.String()
	}
	return out, nil
}
