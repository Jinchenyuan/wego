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
	if err := run(dir, "OrdersRemote", "", "", genOptions{}); err != nil {
		t.Fatal(err)
	}
	generated, err := os.ReadFile(filepath.Join(dir, "zz_ordersRemote_remote.gen.go"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := generate(dir, "OrdersRemote", "orders", genOptions{})
	if err != nil || !bytes.Equal(generated, again) {
		t.Fatalf("unstable output: %v", err)
	}
	for _, expected := range []string{"NewOrdersRemote(", "RegisterOrdersRemote(", "OrdersRemoteHandler.Get", `json:"arg0"`, `json:"arg2"`, "provider.RPCClient()", "registrar.RegisterRPC("} {
		if !bytes.Contains(generated, []byte(expected)) {
			t.Errorf("missing %s", expected)
		}
	}
	if err := run(dir, "OrdersRemote", "", "", genOptions{transport: "wego"}); err != nil {
		t.Fatal(err)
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
		if err := run(dir, "InvalidRemote", "", "out.gen.go", genOptions{}); err == nil {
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
	plain, err := generate(dir, "API", "service", genOptions{})
	if err != nil || bytes.Contains(plain, []byte("WegoEncodeJSON")) {
		t.Fatalf("default: %v", err)
	}
	fast, err := generate(dir, "API", "service", genOptions{fastJSON: true})
	if err != nil {
		t.Fatal(err)
	}
	again, err := generate(dir, "API", "service", genOptions{fastJSON: true})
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

func TestCheckedInContracts(t *testing.T) {
	for _, tc := range []struct {
		dir, name, service string
		fast               bool
		targets            []string
	}{
		{"../../examples/remote", "OrdersRemote", "orders", false, []string{"mesa", "wego"}},
		{"../../examples/remote/internal/detail", "Details", "orders", true, []string{"mesa", "wego"}},
		{"../../examples/rpc", "Echo", "echo", false, []string{"wego"}},
		{"../../examples/remote", "ShippingRemote", "shipping", false, []string{"mesa"}},
	} {
		for _, transport := range tc.targets {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				suffix := "_remote.gen.go"
				if transport == "wego" {
					suffix = "_rpc.gen.go"
				}
				path := filepath.Join(tc.dir, "zz_"+lowerFirst(tc.name)+suffix)
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				got, err := generate(tc.dir, tc.name, tc.service, genOptions{transport: transport, fastJSON: tc.fast})
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("%s is stale, run go generate in %s", path, tc.dir)
				}
				if transport == "wego" {
					for _, dep := range []string{"wego/remote", "wego/rpc/direct", "reflect.Call"} {
						if bytes.Contains(got, []byte(dep)) {
							t.Errorf("generated contract depends on %s", dep)
						}
					}
				}
			})
		}
	}
}

func TestNativeCodecChoice(t *testing.T) {
	dir, err := os.MkdirTemp(".", "binary-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	write(t, dir, "api.go", `package sample
import (
 "context"
 pb "google.golang.org/protobuf/types/known/wrapperspb"
 "google.golang.org/protobuf/types/known/emptypb"
)
type Request = *pb.StringValue
type Response = *emptypb.Empty
type Model struct{ Key string }
type Bytes interface{Send(context.Context, []byte)([]byte,error)}
type Binary interface{Convert(context.Context,Request)(Response,error)}
type Mixed interface{
    Ping(context.Context)error
    Save(context.Context,string,int)(*Model,error)
    Convert(context.Context,Request)(Response,error)
    Download(context.Context,[]byte)([]byte,error)
}
type BadPair interface{Send(context.Context,Request)(string,error)}
type BadValue interface{Send(context.Context,pb.StringValue)(Response,error)}
type BadArgs interface{Send(context.Context,Request,string)(Response,error)}
`)
	for _, tc := range []struct{ name, codec, expected string }{
		{"Bytes", "auto", "Raw"}, {"Bytes", "raw", "Raw"}, {"Bytes", "json", "JSON"}, {"Binary", "protobuf", "Protobuf"}, {"Mixed", "auto", "Protobuf"},
	} {
		for _, binding := range []struct{ transport, suffix string }{
			{"", "_remote.gen.go"}, {"wego", "_rpc.gen.go"},
		} {
			if err := run(dir, tc.name, "", "", genOptions{transport: binding.transport, codec: tc.codec}); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "zz_"+lowerFirst(tc.name)+binding.suffix))
			if err != nil || !bytes.Contains(data, []byte("_wegoCodec."+tc.expected)) {
				t.Fatal(binding, tc, err)
			}
		}
	}
	cmd := exec.Command("go", "build", ".")
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile: %v: %s", err, output)
	}
	write(t, dir, "old.go", "package sample")
	for _, tc := range []struct{ name, transport, codec string }{
		{"BadPair", "wego", "auto"}, {"BadValue", "wego", "auto"}, {"BadArgs", "wego", "auto"},
		{"Mixed", "wego", "raw"}, {"Mixed", "wego", "protobuf"}, {"Bytes", "wego", "protobuf"},
		{"Bytes", "micro", "auto"}, {"BadPair", "mesa", "auto"}, {"Bytes", "invalid", "auto"}, {"Bytes", "wego", "invalid"},
	} {
		err := run(dir, tc.name, "", "old.go", genOptions{transport: tc.transport, codec: tc.codec})
		if err == nil {
			t.Fatal("accepted invalid configuration", tc)
		}
	}
	if data, err := os.ReadFile(filepath.Join(dir, "old.go")); err != nil || string(data) != "package sample" {
		t.Fatal("overwrote output on failure", err)
	}
}
