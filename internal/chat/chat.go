package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/grunclepug/wormhole/internal/rendezvous"
)

// Message represents a chat protocol frame exchanged over Wormhole.
type Message struct {
	Type string `json:"type"` // "chat" or "leave"
	Text string `json:"text,omitempty"`
}

// Options configures chat display and operation modes.
type Options struct {
	Silent      bool // Suppress banners, headers, and prefixes, outputting only raw messages to stdout
	ReceiveOnly bool // One-way mode: only receive messages from peer, do not read from stdin
}

// Run starts the interactive chat session, reading lines from in and writing peer messages to out.
func Run(ctx context.Context, sess *rendezvous.Session, in io.Reader, out io.Writer, errOut io.Writer, opts Options) error {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}

	if !opts.Silent {
		if opts.ReceiveOnly {
			fmt.Fprintln(errOut, "Listening for messages from peer (receive-only mode)...")
			fmt.Fprintln(errOut, "Press Ctrl+C to exit.")
			fmt.Fprintln(errOut, "----------------------------------------------------------")
		} else {
			fmt.Fprintln(errOut, "Connected to peer! Type messages and hit [Enter] to send.")
			fmt.Fprintln(errOut, "Type /quit or /exit to leave the chat.")
			fmt.Fprintln(errOut, "----------------------------------------------------------")
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	isTerm := isTerminal(out)
	useColor := isTerm && !opts.Silent && os.Getenv("NO_COLOR") == ""

	youPrefix := "[you]  "
	peerPrefix := "[peer] "
	if useColor {
		youPrefix = "\033[36m[you]\033[0m  "
		peerPrefix = "\033[33m[peer]\033[0m "
	}

	var wg sync.WaitGroup
	var sendErr, recvErr error
	var once sync.Once

	stop := func(err error) {
		once.Do(func() {
			if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, io.EOF) {
				recvErr = err
			}
			cancel()
		})
	}

	// Receive loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			data, err := sess.ReceiveAppMessage(ctx)
			if err != nil {
				if ctx.Err() == nil {
					if !opts.Silent {
						if isTerm {
							fmt.Fprint(errOut, "\r\033[2K")
						}
						fmt.Fprintln(errOut, "[Peer disconnected]")
					}
					stop(err)
				}
				return
			}

			var msg Message
			if err := json.Unmarshal(data, &msg); err != nil {
				continue
			}

			switch msg.Type {
			case "leave":
				if !opts.Silent {
					if isTerm {
						fmt.Fprint(errOut, "\r\033[2K")
					}
					fmt.Fprintln(errOut, "[Peer left the chat]")
				}
				stop(nil)
				return
			case "chat":
				if opts.Silent {
					fmt.Fprintln(out, msg.Text)
				} else {
					if isTerm {
						fmt.Fprintf(out, "\r\033[2K%s%s\n", peerPrefix, msg.Text)
					} else {
						fmt.Fprintf(out, "%s%s\n", peerPrefix, msg.Text)
					}
				}
			}
		}
	}()

	if !opts.ReceiveOnly {
		// Input / Send loop
		linesChan := make(chan string)
		go func() {
			scanner := bufio.NewScanner(in)
			for scanner.Scan() {
				select {
				case linesChan <- scanner.Text():
				case <-ctx.Done():
					return
				}
			}
			close(linesChan)
		}()

		for {
			select {
			case <-ctx.Done():
				goto done
			case line, ok := <-linesChan:
				if !ok {
					// in reached EOF (e.g. Ctrl+D)
					leaveMsg, _ := json.Marshal(Message{Type: "leave"})
					_ = sess.SendAppMessage(ctx, leaveMsg)
					stop(nil)
					goto done
				}

				trimmed := strings.TrimSpace(line)
				if trimmed == "" {
					continue
				}

				if trimmed == "/quit" || trimmed == "/exit" {
					leaveMsg, _ := json.Marshal(Message{Type: "leave"})
					_ = sess.SendAppMessage(ctx, leaveMsg)
					if !opts.Silent {
						if isTerm {
							fmt.Fprint(errOut, "\033[1A\033[2K\r")
						}
						fmt.Fprintln(errOut, "Leaving chat...")
					}
					stop(nil)
					goto done
				}

				chatMsg, _ := json.Marshal(Message{Type: "chat", Text: line})
				if err := sess.SendAppMessage(ctx, chatMsg); err != nil {
					sendErr = err
					stop(err)
					goto done
				}
				if !opts.Silent {
					if isTerm {
						fmt.Fprintf(out, "\033[1A\033[2K\r%s%s\n", youPrefix, line)
					} else {
						fmt.Fprintf(out, "%s%s\n", youPrefix, line)
					}
				}
			}
		}
	} else {
		// In ReceiveOnly mode, wait until peer leaves or context is canceled
		<-ctx.Done()
	}

done:
	cancel()
	_ = sess.Close(context.Background(), "happy")
	wg.Wait()

	if sendErr != nil && !errors.Is(sendErr, context.Canceled) {
		return fmt.Errorf("sending chat: %w", sendErr)
	}
	if recvErr != nil && !errors.Is(recvErr, context.Canceled) {
		return fmt.Errorf("receiving chat: %w", recvErr)
	}
	return nil
}

func isTerminal(w any) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}
