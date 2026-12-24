// Package transfer sends and receives text, files and directories, using the
// protocol of the reference Magic Wormhole client.
package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

// ErrRejected means the user, or a rule meant to protect them, turned the
// transfer down.
var ErrRejected = errors.New("transfer rejected")

// message is what the two sides exchange through the mailbox. Any of its parts
// can come in a message of its own.
type message struct {
	Transit *transit.Hints `json:"transit,omitempty"`
	Offer   *offer         `json:"offer,omitempty"`
	Answer  *answer        `json:"answer,omitempty"`
	Error   *string        `json:"error,omitempty"`
}

// offer holds one of its fields.
type offer struct {
	Message   *string         `json:"message,omitempty"`
	File      *fileOffer      `json:"file,omitempty"`
	Directory *directoryOffer `json:"directory,omitempty"`
}

type fileOffer struct {
	Filename string `json:"filename"`
	Filesize int64  `json:"filesize"`
	// Resumable says the sender understands answer.Resume. It is an extension
	// that other clients ignore.
	Resumable bool `json:"resumable,omitempty"`
}

type directoryOffer struct {
	Mode     string `json:"mode"`
	Dirname  string `json:"dirname"`
	Zipsize  int64  `json:"zipsize"`
	Numbytes int64  `json:"numbytes"` // unpacked
	Numfiles int64  `json:"numfiles"`
}

const zipMode = "zipfile/deflated"

type answer struct {
	MessageAck string  `json:"message_ack,omitempty"`
	FileAck    string  `json:"file_ack,omitempty"`
	Resume     *resume `json:"resume,omitempty"`
}

// resume asks the sender to skip what the receiver already has. The hash lets
// the sender check that it is the start of the same file. The sender's first
// record is then a resumeReply.
type resume struct {
	Offset int64  `json:"offset"`
	SHA256 string `json:"sha256"`
}

type resumeReply struct {
	Resume bool `json:"resume"` // false: the file is sent from the start
}

// ack is the receiver's last record, once everything is safely stored.
type ack struct {
	Ack    string `json:"ack"`
	SHA256 string `json:"sha256,omitempty"`
}

func send(ctx context.Context, sess *rendezvous.Session, m message) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return sess.SendAppMessage(ctx, data)
}

// receive returns the peer's next message, or the error the peer reports in it.
func receive(ctx context.Context, sess *rendezvous.Session) (message, error) {
	var m message
	data, err := sess.ReceiveAppMessage(ctx)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("the other side sent something unexpected: %w", err)
	}
	if m.Error != nil {
		return m, gaveUp(*m.Error)
	}
	return m, nil
}

// gaveUp is the peer's reason for ending the transfer.
type gaveUp string

func (g gaveUp) Error() string { return fmt.Sprintf("the other side gave up: %.200q", string(g)) }

// connect connects tr, unless the peer gives up in the meantime.
func connect(ctx context.Context, sess *rendezvous.Session, tr *transit.Transit) (*transit.RecordPipe, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	var watch sync.WaitGroup
	watch.Go(func() {
		for {
			_, err := receive(ctx, sess)
			var reason gaveUp
			if errors.As(err, &reason) {
				cancel(reason)
			}
			if err != nil {
				return // without the mailbox, we may still get through
			}
		}
	})
	defer watch.Wait()
	defer cancel(nil)
	return tr.Connect(ctx)
}

// Refuse tells the peer that we are giving up, so it doesn't wait for more. It
// does so even if that is because ctx ended.
func Refuse(ctx context.Context, sess *rendezvous.Session, reason string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_ = send(ctx, sess, message{Error: &reason})
}

func transitKey(sess *rendezvous.Session) ([]byte, error) {
	// Always the default application ID, even if the session has another. The
	// reference client does this, and changing it would break compatibility.
	return sess.DeriveKey(rendezvous.DefaultAppID+"/transit-key", 32)
}

func sendRecord(pipe *transit.RecordPipe, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return pipe.SendRecord(data)
}

func receiveRecord(pipe *transit.RecordPipe, v any) error {
	data, err := pipe.ReceiveRecord()
	if err == io.EOF {
		return errors.New("the connection to the other side was lost")
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
