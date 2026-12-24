package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

// SendOptions configures Send.
type SendOptions struct {
	Transit  transit.Options
	Status   io.Writer // messages about what is going on
	Progress io.Writer // nil for no progress bar
}

// Source is something ready to be sent.
type Source struct {
	file        *os.File
	size        int64
	offer       offer
	description string
}

// Close releases the source.
func (s *Source) Close() { _ = s.file.Close() }

// String describes the source to the user.
func (s *Source) String() string { return s.description }

// OpenPath prepares a file or directory for sending. A directory is packed
// into a temporary zip file first.
func OpenPath(ctx context.Context, path string) (*Source, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	// The receiver gets the name the user typed, not that of a link's target.
	name := filepath.Base(path)
	if st.IsDir() {
		// Package filepath takes link/.. for the directory that the link is in,
		// but it is the one above the link's target.
		if path, err = filepath.EvalSymlinks(path); err != nil {
			return nil, err
		}
		if name == "." || name == ".." {
			abs, err := filepath.Abs(path)
			if err != nil {
				return nil, err
			}
			name = filepath.Base(abs)
		}
	}

	switch {
	case st.Mode().IsRegular():
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		st, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		return &Source{
			file:        f,
			size:        st.Size(),
			offer:       offer{File: &fileOffer{Filename: name, Filesize: st.Size(), Resumable: true}},
			description: fmt.Sprintf("file %q (%s)", name, FormatBytes(st.Size())),
		}, nil
	case st.IsDir():
		if name == string(filepath.Separator) {
			return nil, errors.New("can't send the root directory")
		}
		return packSource(ctx, path, name)
	}
	return nil, fmt.Errorf("%s is neither a file nor a directory", path)
}

func packSource(ctx context.Context, path, name string) (*Source, error) {
	f, err := tempFile(spoolDir())
	if err != nil {
		return nil, err
	}
	numBytes, numFiles, err := packDirectory(ctx, f, path)
	if err != nil {
		f.Close()
		return nil, err
	}
	size, err := rewind(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Source{
		file: f,
		size: size,
		offer: offer{Directory: &directoryOffer{
			Mode: zipMode, Dirname: name, Zipsize: size, Numbytes: numBytes, Numfiles: numFiles,
		}},
		description: fmt.Sprintf("directory %q (%d files, %s)", name, numFiles, FormatBytes(numBytes)),
	}, nil
}

// Spool reads r to its end into a temporary file. The protocol needs to know
// the size of what it sends in advance.
func Spool(r io.Reader, name string) (*Source, error) {
	f, err := tempFile(spoolDir())
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return nil, err
	}
	size, err := rewind(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Source{
		file:        f,
		size:        size,
		offer:       offer{File: &fileOffer{Filename: name, Filesize: size}},
		description: FormatBytes(size),
	}, nil
}

func rewind(f *os.File) (size int64, err error) {
	if size, err = f.Seek(0, io.SeekEnd); err != nil {
		return 0, err
	}
	_, err = f.Seek(0, io.SeekStart)
	return size, err
}

// CheckText tells whether SendText can send text.
func CheckText(text string) error {
	if !utf8.ValidString(text) {
		return errors.New("the text is not valid UTF-8; send it as a file")
	}
	data, err := json.Marshal(message{Offer: &offer{Message: &text}})
	if err != nil {
		return err
	}
	if len(data) > rendezvous.MaxMessage {
		return errors.New("the text is too long; send it as a file")
	}
	return nil
}

// SendText sends a message, which the peer gets without a transit connection.
func SendText(ctx context.Context, sess *rendezvous.Session, text string) error {
	if err := send(ctx, sess, message{Offer: &offer{Message: &text}}); err != nil {
		return err
	}
	for {
		m, err := receive(ctx, sess)
		if err != nil {
			return err
		}
		if m.Answer == nil {
			continue
		}
		if m.Answer.MessageAck != "ok" {
			return fmt.Errorf("the other side did not accept the message: %.200q", m.Answer.MessageAck)
		}
		return nil
	}
}

// Send offers src to the peer and, once they accept, transfers it. It returns
// nil only when the peer has confirmed that it stored the same data.
func Send(ctx context.Context, sess *rendezvous.Session, src *Source, opts SendOptions) (err error) {
	key, err := transitKey(sess)
	if err != nil {
		return err
	}
	tr, err := transit.New(transit.RoleSender, key, opts.Transit)
	if err != nil {
		return err
	}
	defer tr.Close()

	// The reference client needs the hints before the offer.
	hints := tr.Hints()
	if err := send(ctx, sess, message{Transit: &hints}); err != nil {
		return err
	}
	if err := send(ctx, sess, message{Offer: &src.offer}); err != nil {
		return err
	}
	var ans *answer
	for ans == nil {
		m, err := receive(ctx, sess)
		if err != nil {
			return err
		}
		if m.Transit != nil {
			tr.AddPeerHints(*m.Transit)
		}
		ans = m.Answer
	}
	if ans.FileAck != "ok" {
		return fmt.Errorf("the other side did not accept the transfer: %.200q", ans.FileAck)
	}

	pipe, err := connect(ctx, sess, tr)
	if err != nil {
		return err
	}
	defer pipe.Close()
	defer closeOnCancel(ctx, pipe, &err)()
	fmt.Fprintf(opts.Status, "Sending to %s...\n", pipe.RemoteAddr())

	hasher := sha256.New()
	offset, err := resumeFrom(ctx, src, ans.Resume, hasher, pipe)
	if err != nil {
		return err
	}
	if offset > 0 {
		fmt.Fprintf(opts.Status, "Resuming at %s of %s.\n", FormatBytes(offset), FormatBytes(src.size))
	}
	bar := newProgress(opts.Progress, src.size, offset)
	err = pipe.SendFrom(io.TeeReader(src.file, hasher), src.size-offset, bar.set)
	bar.finish()
	if err != nil {
		return err
	}

	var a ack
	if err := receiveRecord(pipe, &a); err != nil {
		return fmt.Errorf("the other side did not confirm the transfer: %w", err)
	}
	if a.Ack != "ok" {
		return fmt.Errorf("the other side reports a failure: %.200q", a.Ack)
	}
	if a.SHA256 != "" && a.SHA256 != hex.EncodeToString(hasher.Sum(nil)) {
		return errors.New("the other side received something different: the checksums don't match")
	}
	return nil
}

// resumeFrom settles a request to resume and returns the offset to send from.
// The part it skips goes through hasher, which must cover the whole file.
func resumeFrom(ctx context.Context, src *Source, req *resume, hasher hash.Hash, pipe *transit.RecordPipe) (int64, error) {
	if req == nil {
		return 0, nil
	}
	if src.offer.File == nil || !src.offer.File.Resumable {
		return 0, errors.New("the other side asked to resume something that can't be")
	}
	var check resumeCheck
	if req.Offset > 0 && req.Offset <= src.size {
		if _, err := io.CopyN(hasher, ctxReader{ctx, src.file}, req.Offset); err != nil {
			return 0, fmt.Errorf("reading the source: %w", err)
		}
		check.SHA256 = hex.EncodeToString(hasher.Sum(nil))
	}
	if err := sendRecord(pipe, check); err != nil {
		return 0, err
	}
	var reply resumeReply
	if err := receiveRecord(pipe, &reply); err != nil {
		return 0, err
	}
	if reply.Resume && check.SHA256 != "" {
		return req.Offset, nil
	}
	hasher.Reset()
	_, err := src.file.Seek(0, io.SeekStart)
	return 0, err
}

// closeOnCancel closes pipe when ctx ends, which unblocks whoever uses it, and
// makes sure the caller then reports the cancellation. Defer what it returns.
func closeOnCancel(ctx context.Context, pipe *transit.RecordPipe, err *error) func() {
	stop := context.AfterFunc(ctx, func() { pipe.Close() })
	return func() {
		stop()
		if *err != nil && ctx.Err() != nil {
			*err = ctx.Err()
		}
	}
}
