package main

import (
	"bytes"
	"embed"
	"fmt"
	"go/format"
	"strconv"
	"strings"
	"text/template"
)

//go:embed templates/*.go.tmpl
var sources embed.FS

var templates = template.Must(template.New("contract").Funcs(template.FuncMap{
	"quote": strconv.Quote,
}).ParseFS(sources, "templates/*.go.tmpl"))

func generate(dir, name, service string, fastJSON bool) ([]byte, error) {
	if strings.TrimSpace(service) == "" || strings.ContainsAny(service, " \t\n\r") {
		return nil, fmt.Errorf("invalid service name %q", service)
	}
	c, err := parseContract(dir, name, service, fastJSON)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, file := range []string{"types.go.tmpl", "handler.go.tmpl", "client.go.tmpl"} {
		if err := templates.ExecuteTemplate(&buf, file, c); err != nil {
			return nil, err
		}
	}
	if len(c.JSONFrames) > 0 {
		if err := templates.ExecuteTemplate(&buf, "json.go.tmpl", c); err != nil {
			return nil, err
		}
	}
	return format.Source(buf.Bytes())
}
