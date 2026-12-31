// Command tcp-server runs a loopback echo server under Mesa.
package main

import (
	"context"
	"flag"
	"io"
	"log"
	"net"
	"time"

	"github.com/Jinchenyuan/wego"
	"github.com/Jinchenyuan/wego/transport/tcp"
)

func main() {
	port := flag.Int("port", 9000, "loopback TCP port")
	flag.Parse()
	server := tcp.NewTCPServer(
		tcp.WithHost(net.IPv4(127, 0, 0, 1)),
		tcp.WithPort(*port),
		tcp.WithMaxConnections(256),
		tcp.WithIdleTimeout(time.Minute),
		tcp.WithWriteTimeout(5*time.Second),
		tcp.WithHandler(echo),
	)
	m, err := wego.New(wego.WithServers(server), wego.WithShutdownTimeout(10*time.Second))
	if err != nil {
		log.Fatal(err)
	}
	if err := m.Run(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func echo(ctx context.Context, c net.Conn) {
	// Shutdown wakes the blocked read and leaves a final write possible.
	_, _ = io.Copy(c, c)
	if ctx.Err() != nil {
		_, _ = io.WriteString(c, "bye\n")
	}
}
