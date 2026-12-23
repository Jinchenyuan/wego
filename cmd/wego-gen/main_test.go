package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestGenerateAndCompile(t *testing.T) {
	dir, err := os.MkdirTemp(".", "contract-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	write(t, dir, "ignored.go", "//go:build ignore\n\npackage other\ntype OrdersRemote interface{}")
	write(t, dir, "orders.go", `package sample
import (
    ctx "context"
    "encoding/json"
    "time"
    client "net/url"
    "go.etcd.io/etcd/client/v3"
)
type Order struct{ID string}
type OrdersRemote interface {
    Ping(ctx.Context) error
    Get(ctx.Context, string, time.Time) (*Order,error)
    Save(c ctx.Context,id, value string, data map[string][]json.RawMessage) error
    List(ctx.Context, [2]int, *client.URL, clientv3.LeaseID) ([]Order,error)
}`)
	if err := run(dir, "OrdersRemote", "", "", false); err != nil {
		t.Fatal(err)
	}
	generated, err := os.ReadFile(filepath.Join(dir, "zz_ordersRemote_remote.gen.go"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := generate(dir, "OrdersRemote", "orders", false)
	if err != nil || !bytes.Equal(generated, again) {
		t.Fatalf("unstable output: %v", err)
	}
	for _, expected := range []string{"NewOrdersRemote(", "RegisterOrdersRemote(", "OrdersRemoteHandler.Get", `json:"arg0"`, `json:"arg2"`, "WithRetries(0)"} {
		if !bytes.Contains(generated, []byte(expected)) {
			t.Errorf("missing %s", expected)
		}
	}
	cmd := exec.Command("go", "build", ".")
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v: %s", err, output)
	}
}

func TestInvalidContracts(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "out.gen.go", "package sample")
	for _, decl := range []string{
		"[T any] interface{ Get(context.Context,T) error }",
		"interface{ error }", "interface{ ping(context.Context) error }",
		"interface{ Get(string) error }", "interface{ Get(context.Context) }",
		"interface{ Get(context.Context,...int) error }", "interface{ Get(context.Context) (int,bool,error) }",
		"interface{ Get(context.Context,chan int) error }", "interface{ Get(context.Context) (func(),error) }",
		"interface{ Get(context.Context,map[bool]int) error }",
		"interface{ Get(context.Context,struct{Ch chan int}) error }",
		"interface{ Get(context.Context,context.Context) error }",
	} {
		write(t, dir, "api.go", `package sample; import "context"; type InvalidRemote `+decl)
		if err := run(dir, "InvalidRemote", "", "out.gen.go", false); err == nil {
			t.Errorf("accepted %s", decl)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "out.gen.go")); err != nil || strings.TrimSpace(string(data)) != "package sample" {
		t.Fatal("overwrote previous output")
	}
}

func TestFastJSONSelection(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "api.go", `package sample
import "context"
type Row struct{ Key string; N int; OK bool }
type List struct{ Title string; Items []Row; More []Row }
type Custom struct{ Items []Row }
func (*Custom) MarshalJSON() ([]byte,error) {return nil,nil}
type Nested struct { Items []Custom }
type Map struct { Index map[string]int; Items []Row }
type Embedded struct { Row; Items []Row }
type Tagged struct { Items []Row `+"`json:\"items,omitempty\"`"+` }
type API interface{
	Save(context.Context,List) (List,error)
	Get(context.Context) (List,error)
	Skip(context.Context,Custom) (Nested,error)
	Other(context.Context,Map) (Embedded,error)
	Options(context.Context,Tagged) (Row,error)
	Multiple(context.Context,List,string) error
}`)
	plain, err := generate(dir, "API", "service", false)
	if err != nil || bytes.Contains(plain, []byte("WegoEncodeJSON")) {
		t.Fatalf("default: %v", err)
	}
	fast, err := generate(dir, "API", "service", true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := generate(dir, "API", "service", true)
	if err != nil || !bytes.Equal(fast, again) {
		t.Fatalf("unstable codec: %v", err)
	}
	for _, name := range []string{"APISaveRequest", "APISaveResponse", "APIGetResponse"} {
		for _, method := range []string{"WegoEncodeJSON", "WegoDecodeJSON"} {
			if !bytes.Contains(fast, []byte("*"+name+") "+method)) {
				t.Errorf("missing %s.%s", name, method)
			}
		}
	}
	if bytes.Count(fast, []byte("WegoEncodeJSON(")) != 3 || bytes.Count(fast, []byte("WegoDecodeJSON(")) != 3 ||
		bytes.Count(fast, []byte("func _APIEncodeList(")) != 1 {
		t.Fatal("generated for unsupported shape or duplicated helper")
	}
}
