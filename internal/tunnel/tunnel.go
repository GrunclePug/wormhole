package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
	"github.com/hashicorp/yamux"
)

// ConnectTransit establishes an encrypted, authenticated full-duplex RecordPipe between two peers.
func ConnectTransit(ctx context.Context, sess *rendezvous.Session, role transit.Role, transitRelay string) (*transit.RecordPipe, error) {
	transitKey, err := sess.DeriveKey(rendezvous.DefaultAppID+"/tunnel-key", 32)
	if err != nil {
		return nil, fmt.Errorf("deriving transit key: %w", err)
	}

	ts, err := transit.NewTransit(role, transitKey, sess.Side(), transitRelay)
	if err != nil {
		return nil, fmt.Errorf("creating transit: %w", err)
	}
	if err := ts.StartListener(); err != nil {
		return nil, fmt.Errorf("starting transit listener: %w", err)
	}
	defer ts.CloseListener()

	// Exchange hints
	hints := ts.GetConnectionHints()
	hintsPayload, err := json.Marshal(map[string]any{
		"transit": hints,
	})
	if err != nil {
		return nil, err
	}

	if err := sess.SendAppMessage(ctx, hintsPayload); err != nil {
		return nil, fmt.Errorf("sending hints: %w", err)
	}

	peerMsgBytes, err := sess.ReceiveAppMessage(ctx)
	if err != nil {
		return nil, fmt.Errorf("receiving peer hints: %w", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(peerMsgBytes, &raw); err != nil {
		return nil, fmt.Errorf("decoding peer hints: %w", err)
	}

	if tr, ok := raw["transit"].(map[string]any); ok {
		if peerHints, ok := tr["hints-v1"].([]any); ok {
			ts.AddPeerHints(peerHints)
		}
	}

	pipe, err := ts.Connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("transit connection failed: %w", err)
	}

	return pipe, nil
}

// ServeTarget accepts incoming streams from the yamux session and forwards them to targetAddr.
func ServeTarget(ctx context.Context, ySession *yamux.Session, targetAddr string, logWriter io.Writer) error {
	// Normalize target address (e.g. "3000" -> "127.0.0.1:3000")
	if !strings.Contains(targetAddr, ":") {
		targetAddr = "127.0.0.1:" + targetAddr
	}

	if logWriter != nil {
		fmt.Fprintf(logWriter, "Forwarding tunnel streams to %s\n", targetAddr)
	}

	for {
		stream, err := ySession.AcceptStream()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "session shutdown") {
					return nil
				}
				return err
			}
		}

		go func(str net.Conn) {
			defer str.Close()
			var d net.Dialer
			targetConn, err := d.DialContext(ctx, "tcp", targetAddr)
			if err != nil {
				if logWriter != nil {
					fmt.Fprintf(logWriter, "Failed to connect to local target %s: %v\n", targetAddr, err)
				}
				return
			}
			defer targetConn.Close()

			BridgeConns(str, targetConn)
		}(stream)
	}
}

// ServeListener listens on localAddr and forwards incoming TCP connections through yamux streams.
func ServeListener(ctx context.Context, ySession *yamux.Session, localAddr string, logWriter io.Writer) error {
	// Normalize local address (e.g. "8080" -> "127.0.0.1:8080")
	if !strings.Contains(localAddr, ":") {
		localAddr = "127.0.0.1:" + localAddr
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", localAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", localAddr, err)
	}
	defer ln.Close()

	if logWriter != nil {
		fmt.Fprintf(logWriter, "Listening on %s (forwarding across tunnel)...\n", ln.Addr().String())
	}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}

		go func(c net.Conn) {
			defer c.Close()
			stream, err := ySession.OpenStream()
			if err != nil {
				if logWriter != nil {
					fmt.Fprintf(logWriter, "Failed to open tunnel stream: %v\n", err)
				}
				return
			}
			defer stream.Close()

			BridgeConns(c, stream)
		}(conn)
	}
}

// BridgeStdio connects os.Stdin and os.Stdout to a single yamux stream (for ProxyCommand mode).
func BridgeStdio(ctx context.Context, ySession *yamux.Session) error {
	stream, err := ySession.OpenStream()
	if err != nil {
		return fmt.Errorf("opening tunnel stream for stdio: %w", err)
	}
	defer stream.Close()

	var wg sync.WaitGroup
	wg.Add(2)

	// Stdin -> stream
	go func() {
		defer wg.Done()
		_, _ = io.Copy(stream, os.Stdin)
		_ = stream.Close()
	}()

	// stream -> Stdout
	go func() {
		defer wg.Done()
		_, _ = io.Copy(os.Stdout, stream)
	}()

	wg.Wait()
	return nil
}

// BridgeConns bi-directionally copies between two streams until both close.
func BridgeConns(c1, c2 net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		defer dst.Close()
		defer src.Close()
		_, _ = io.Copy(dst, src)
	}

	go pipe(c1, c2)
	go pipe(c2, c1)

	wg.Wait()
}
