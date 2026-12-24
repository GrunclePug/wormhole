package relay

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"
)

type Server struct {
	Mailbox *MailboxServer
	Transit *TransitServer
}

func NewServer() *Server {
	return &Server{
		Mailbox: NewMailboxServer(),
		Transit: NewTransitServer(),
	}
}

func (s *Server) Run(ctx context.Context, wsAddr, transitAddr string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	mux := http.NewServeMux()
	mux.Handle("/v1", s.Mailbox)
	mux.Handle("/", s.Mailbox)

	httpServer := &http.Server{
		Addr:    wsAddr,
		Handler: mux,
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// Start Mailbox server
	wg.Add(1)
	go func() {
		defer wg.Done()
		var lc net.ListenConfig
		ln, err := lc.Listen(ctx, "tcp", wsAddr)
		if err != nil {
			errCh <- fmt.Errorf("mailbox listen %s: %w", wsAddr, err)
			cancel()
			return
		}
		defer ln.Close()

		go func() {
			<-ctx.Done()
			shutdownCtx, sCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer sCancel()
			_ = httpServer.Shutdown(shutdownCtx)
		}()

		if err := httpServer.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("mailbox server: %w", err)
			cancel()
		}
	}()

	// Start Transit server
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := s.Transit.ListenAndServe(ctx, transitAddr); err != nil {
			errCh <- fmt.Errorf("transit server: %w", err)
			cancel()
		}
	}()

	wg.Wait()
	close(errCh)

	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}
