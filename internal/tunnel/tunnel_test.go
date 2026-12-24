package tunnel_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/grunclepug/wormhole/internal/relay"
	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/grunclepug/wormhole/internal/tunnel"
	"github.com/hashicorp/yamux"
)

func TestTunnelE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Start target HTTP server
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "Hello through Wormhole Tunnel! Path: %s", r.URL.Path)
	}))
	defer targetServer.Close()

	targetAddr := targetServer.Listener.Addr().String()

	// 2. Start embedded relay & transit server
	srv := relay.NewServer()

	wsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	wsAddr := wsLn.Addr().String()
	_ = wsLn.Close()

	transitLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	transitAddr := transitLn.Addr().String()
	_ = transitLn.Close()

	go func() {
		_ = srv.Run(ctx, wsAddr, transitAddr)
	}()
	time.Sleep(50 * time.Millisecond)

	relayURL := "ws://" + wsAddr + "/v1"
	transitHelper := "tcp:" + transitAddr
	appID := "test/tunnel"

	// 3. Establish rendezvous sessions
	sHost, code, err := rendezvous.NewSenderSession(ctx, relayURL, appID, 2)
	if err != nil {
		t.Fatalf("host session: %v", err)
	}
	defer sHost.Close(context.Background(), "happy")

	sClient, err := rendezvous.NewReceiverSession(ctx, relayURL, appID, code)
	if err != nil {
		t.Fatalf("client session: %v", err)
	}
	defer sClient.Close(context.Background(), "happy")

	var wgKey sync.WaitGroup
	wgKey.Add(2)
	go func() {
		defer wgKey.Done()
		_, _, _ = sHost.EstablishKey(ctx)
	}()
	go func() {
		defer wgKey.Done()
		_, _, _ = sClient.EstablishKey(ctx)
	}()
	wgKey.Wait()

	// 4. Connect transit
	var hostPipe, clientPipe *transit.RecordPipe
	var hostErr, clientErr error
	var wgTransit sync.WaitGroup
	wgTransit.Add(2)

	go func() {
		defer wgTransit.Done()
		hostPipe, hostErr = tunnel.ConnectTransit(ctx, sHost, transit.RoleSender, transitHelper)
	}()
	go func() {
		defer wgTransit.Done()
		clientPipe, clientErr = tunnel.ConnectTransit(ctx, sClient, transit.RoleReceiver, transitHelper)
	}()
	wgTransit.Wait()

	if hostErr != nil {
		t.Fatalf("host transit: %v", hostErr)
	}
	if clientErr != nil {
		t.Fatalf("client transit: %v", clientErr)
	}
	defer hostPipe.Close()
	defer clientPipe.Close()

	// 5. Initialize yamux sessions
	yHost, err := yamux.Server(hostPipe, nil)
	if err != nil {
		t.Fatalf("yamux server: %v", err)
	}
	defer yHost.Close()

	yClient, err := yamux.Client(clientPipe, nil)
	if err != nil {
		t.Fatalf("yamux client: %v", err)
	}
	defer yClient.Close()

	// 6. Start Host forwarder (reverse proxy to target HTTP server)
	go func() {
		_ = tunnel.ServeTarget(ctx, yHost, targetAddr, nil)
	}()

	// 7. Find a free local port for Client listener
	listenLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	clientListenAddr := listenLn.Addr().String()
	_ = listenLn.Close()

	// Start Client listener
	go func() {
		_ = tunnel.ServeListener(ctx, yClient, clientListenAddr, nil)
	}()
	time.Sleep(50 * time.Millisecond)

	// 8. Test HTTP request through the tunnel!
	resp, err := http.Get("http://" + clientListenAddr + "/test-endpoint")
	if err != nil {
		t.Fatalf("GET through tunnel: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading response body: %v", err)
	}

	expected := "Hello through Wormhole Tunnel! Path: /test-endpoint"
	if string(body) != expected {
		t.Fatalf("response mismatch: got %q, want %q", string(body), expected)
	}
}
