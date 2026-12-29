package codegen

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

func generate(dir, name, service string, opts genOptions) ([]byte, error) {
	if strings.TrimSpace(service) == "" || strings.ContainsAny(service, " \t\n\r") {
		return nil, fmt.Errorf("invalid service name %q", service)
	}
	switch opts.transport {
	case "", "mesa", "wego":
	default:
		return nil, fmt.Errorf("unsupported transport %q", opts.transport)
	}
	switch opts.codec {
	case "", "auto", "json", "raw", "protobuf":
	default:
		return nil, fmt.Errorf("unsupported codec %q", opts.codec)
	}
	c, err := parseContract(dir, name, service, opts)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	for _, file := range []string{"types.go.tmpl", "rpc.go.tmpl"} {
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
