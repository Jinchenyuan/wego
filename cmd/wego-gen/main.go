// Command wego-gen generates Wego RPC proxies and handlers from Go interfaces.
package main

import (
	"errors"
	"flag"
	"fmt"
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

func main() {
	var opts genOptions
	flag.StringVar(&opts.transport, "transport", "mesa", "Wego RPC binding: mesa or wego (standalone)")
	flag.StringVar(&opts.codec, "codec", "auto", "Wego codec: auto, json, protobuf or raw")
	dir := flag.String("dir", ".", "directory containing the interface")
	name := flag.String("type", "", "remote interface name")
	service := flag.String("service", "", "target service name in the registry")
	output := flag.String("out", "", "output file relative to -dir")
	flag.BoolVar(&opts.fastJSON, "fast-json", false, "specialize JSON for supported record slices")
	flag.Parse()
	if err := run(*dir, *name, *service, *output, opts); err != nil {
		fmt.Fprintln(os.Stderr, "wego-gen:", err)
		os.Exit(1)
	}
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
