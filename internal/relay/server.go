// Package relay is a self-contained Magic Wormhole relay: the mailbox server
// that introduces two clients, and the transit relay that carries their
// traffic when they can't reach each other directly. It keeps everything in
// memory.
//
// Neither half can read what it carries. Both accept anyone who connects, so
// whoever can reach the ports can use the relay.
package relay

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

// Server is a relay with both of its listeners open.
type Server struct {
	mailboxLn net.Listener
	transitLn net.Listener
}

// Listen opens the mailbox (WebSocket) and transit (TCP) listeners.
func Listen(ctx context.Context, mailboxAddr, transitAddr string) (*Server, error) {
	var lc net.ListenConfig
	mln, err := lc.Listen(ctx, "tcp", mailboxAddr)
	if err != nil {
		return nil, fmt.Errorf("mailbox server: %w", err)
	}
	tln, err := lc.Listen(ctx, "tcp", transitAddr)
	if err != nil {
		mln.Close()
		return nil, fmt.Errorf("transit relay: %w", err)
	}
	return &Server{mailboxLn: limitGuests(mln), transitLn: limitGuests(tln)}, nil
}

// MailboxURL returns the WebSocket URL clients connect to.
func (s *Server) MailboxURL() string {
	return "ws://" + s.mailboxLn.Addr().String() + "/v1"
}

// TransitAddr returns the transit relay's address, as clients expect it.
func (s *Server) TransitAddr() string {
	return "tcp:" + s.transitLn.Addr().String()
}

// Serve runs the relay until ctx is done or one of its halves fails.
func (s *Server) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	httpServer := &http.Server{
		Handler:           newMailboxServer(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    8 << 10,
		// Shutdown leaves WebSockets alone, so tie them to ctx instead.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	stop := context.AfterFunc(ctx, func() {
		httpServer.Close()
		s.transitLn.Close()
	})
	defer stop()

	var wg sync.WaitGroup
	var mailboxErr, transitErr error
	wg.Go(func() {
		defer cancel()
		if err := httpServer.Serve(s.mailboxLn); !errors.Is(err, http.ErrServerClosed) {
			mailboxErr = fmt.Errorf("mailbox server: %w", err)
		}
	})
	wg.Go(func() {
		defer cancel()
		if err := newTransitServer().serve(ctx, s.transitLn); err != nil {
			transitErr = fmt.Errorf("transit relay: %w", err)
		}
	})
	wg.Wait()
	return errors.Join(mailboxErr, transitErr)
}
