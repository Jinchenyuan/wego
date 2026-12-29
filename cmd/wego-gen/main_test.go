package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jinchenyuan/wego/rpc/codegen"
)

func TestCheckedInContracts(t *testing.T) {
	for _, tc := range []struct {
		dir, name, service string
		fast               bool
		targets            []string
	}{
		{"../../examples/remote", "OrdersRemote", "orders", false, []string{"mesa", "wego"}},
		{"../../internal/rpctest/detail", "Details", "orders", true, []string{"mesa", "wego"}},
		{"../../examples/rpc", "Echo", "echo", false, []string{"wego"}},
		{"../../examples/remote", "ShippingRemote", "shipping", false, []string{"mesa"}},
	} {
		for _, transport := range tc.targets {
			t.Run(tc.name+"/"+transport, func(t *testing.T) {
				suffix := "_remote.gen.go"
				if transport == "wego" {
					suffix = "_rpc.gen.go"
				}
				path := filepath.Join(tc.dir, "zz_"+strings.ToLower(tc.name[:1])+tc.name[1:]+suffix)
				want, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				output := filepath.Join(t.TempDir(), "binding.go")
				args := []string{"-dir", tc.dir, "-type", tc.name, "-service", tc.service, "-transport", transport, "-out", output}
				if tc.fast {
					args = append(args, "-fast-json")
				}
				if err := codegen.Run(args); err != nil {
					t.Fatal(err)
				}
				got, err := os.ReadFile(output)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("%s is stale, run go generate in %s", path, tc.dir)
				}
				for _, dep := range []string{`"github.com/Jinchenyuan/wego"`, "wego/remote", "wego/rpc/direct", "reflect.Call"} {
					if bytes.Contains(got, []byte(dep)) {
						t.Errorf("generated contract depends on %s", dep)
					}
				}
				if transport == "mesa" && !bytes.Contains(got, []byte("provider _wegoRPC.ClientProvider")) {
					t.Error("Mesa proxy must use rpc.ClientProvider")
				}
			})
		}
	}
}
