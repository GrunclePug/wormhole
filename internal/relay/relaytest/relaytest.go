// Package relaytest runs the embedded relay on loopback for tests.
package relaytest

import (
	"context"
	"testing"

	"github.com/grunclepug/wormhole/internal/relay"
)

// Start runs a relay until the test ends. It returns the two addresses in the
// form that clients take them.
func Start(t testing.TB) (mailboxURL, transitAddr string) {
	t.Helper()
	srv, err := relay.Listen(t.Context(), "127.0.0.1:0", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("relay: %v", err)
		}
	})
	return srv.MailboxURL(), srv.TransitAddr()
}
