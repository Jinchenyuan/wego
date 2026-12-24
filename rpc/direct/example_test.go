package direct_test

import (
	"context"
	"fmt"
	"sync"

	"github.com/Jinchenyuan/wego/rpc"
	"github.com/Jinchenyuan/wego/rpc/codec"
	"github.com/Jinchenyuan/wego/rpc/direct"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func Example() {
	ctx := context.Background()
	s := direct.NewServer()
	err := direct.Register(s, "orders", "get", codec.Protobuf,
		func(_ context.Context, id *wrapperspb.StringValue) (*wrapperspb.StringValue, error) {
			return wrapperspb.String("accepted " + id.Value), nil
		})
	if err != nil {
		panic(err)
	}
	if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
		panic(err)
	}
	defer s.Stop(ctx)
	c, err := direct.Dial(ctx, s.Addr().String())
	if err != nil {
		panic(err)
	}
	defer c.Close()
	var result wrapperspb.StringValue
	if err := c.Call(ctx, "orders", "get", wrapperspb.String("order-1"), &result, rpc.WithCodec(codec.Protobuf)); err != nil {
		panic(err)
	}
	fmt.Println(result.Value)
	// Output: accepted order-1
}

func ExampleDialPool() {
	ctx := context.Background()
	s := direct.NewMuxServer(direct.WithMaxHandlers(128))
	if err := direct.Register(s, "echo", "bytes", codec.Raw,
		func(_ context.Context, data *[]byte) (*[]byte, error) { return data, nil }); err != nil {
		panic(err)
	}
	if err := s.Start(ctx, "127.0.0.1:0"); err != nil {
		panic(err)
	}
	defer s.Stop(ctx)

	p, err := direct.DialPool(ctx, s.Addr().String(), direct.WithPoolSize(1))
	if err != nil {
		panic(err)
	}
	defer p.Close()
	var wg sync.WaitGroup
	var results [4][]byte
	for i := range results {
		wg.Go(func() {
			if err := p.Call(ctx, "echo", "bytes", []byte{byte(i)}, &results[i], rpc.WithCodec(codec.Raw)); err != nil {
				panic(err)
			}
		})
	}
	wg.Wait()
	fmt.Println(results, p.Stats().Dials)
	// Output: [[0] [1] [2] [3]] 1
}
