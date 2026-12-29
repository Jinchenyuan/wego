// Package codegen implements the wego-gen command for both Wego modules.
package codegen

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

type genOptions struct {
	transport, codec string
	fastJSON         bool
}

// Run generates a binding from the command arguments, excluding the program name.
func Run(args []string) error {
	flags := flag.NewFlagSet("wego-gen", flag.ContinueOnError)
	var opts genOptions
	flags.StringVar(&opts.transport, "transport", "mesa", "Wego RPC binding: mesa or wego (standalone)")
	flags.StringVar(&opts.codec, "codec", "auto", "Wego codec: auto, json, protobuf or raw")
	dir := flags.String("dir", ".", "directory containing the interface")
	name := flags.String("type", "", "remote interface name")
	service := flags.String("service", "", "target service name in the registry")
	output := flags.String("out", "", "output file relative to -dir")
	flags.BoolVar(&opts.fastJSON, "fast-json", false, "specialize JSON for supported record slices")
	if err := flags.Parse(args); err != nil {
		return err
	}
	return run(*dir, *name, *service, *output, opts)
}

func run(dir, name, service, output string, opts genOptions) error {
	if name == "" {
		return errors.New("-type is required")
	}
	if service == "" {
		service = defaultServiceName(name)
	}
	if output == "" {
		suffix := "_remote.gen.go"
		if opts.transport == "wego" {
			suffix = "_rpc.gen.go"
		}
		output = "zz_" + lowerFirst(name) + suffix
	}
	if !filepath.IsAbs(output) {
		output = filepath.Join(dir, output)
	}
	data, err := generate(dir, name, service, opts)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(output), ".wego-gen-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(0644)
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), output)
}

func defaultServiceName(name string) string {
	if base := strings.TrimSuffix(name, "Remote"); base != "" {
		name = base
	}
	return lowerFirst(name)
}

func lowerFirst(name string) string {
	if name == "" {
		return ""
	}
	r, n := utf8.DecodeRuneInString(name)
	return string(unicode.ToLower(r)) + name[n:]
}
