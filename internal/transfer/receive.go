package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/safe"
	"github.com/grunclepug/wormhole/internal/transit"
)

// maxHintMessages is how many we keep until the offer arrives.
const maxHintMessages = 4

// ReceiveOptions configures Receive.
type ReceiveOptions struct {
	Transit  transit.Options
	Status   io.Writer // messages about what is going on
	Progress io.Writer // nil for no progress bar

	// Text shows a text message.
	Text func(text string) error
	// Stdout, if set, gets the contents of a file, or a directory as a zip
	// file, instead of the disk.
	Stdout io.Writer
	// Output is where to store a file or directory: a new name, or an existing
	// directory to put it in. If empty, it goes into the current directory
	// under the name the peer gave it.
	Output string
	// Accept skips the question whether to accept. It never lets the peer
	// pick an existing file to overwrite.
	Accept bool
	// Confirm asks the user a yes-or-no question. byDefault is the answer if
	// they just press Enter.
	Confirm func(ctx context.Context, question string, byDefault bool) (bool, error)
	// Resume continues an interrupted transfer of a file.
	Resume bool
}

// ReceiveText waits for a text message and hands it to accept. The peer is told
// that it arrived only if accept succeeds.
func ReceiveText(ctx context.Context, sess *rendezvous.Session, accept func(text string) error) error {
	off, _, err := awaitOffer(ctx, sess)
	if err != nil {
		return err
	}
	if off.Message == nil {
		return errors.New("the other side is sending something other than text")
	}
	return acceptText(ctx, sess, *off.Message, accept)
}

func acceptText(ctx context.Context, sess *rendezvous.Session, text string, accept func(string) error) error {
	if err := accept(text); err != nil {
		return err
	}
	return send(ctx, sess, message{Answer: &answer{MessageAck: "ok"}})
}

func awaitOffer(ctx context.Context, sess *rendezvous.Session) (*offer, []transit.Hints, error) {
	var hints []transit.Hints
	for {
		m, err := receive(ctx, sess)
		if err != nil {
			return nil, nil, err
		}
		if m.Transit != nil && len(hints) < maxHintMessages {
			hints = append(hints, m.Transit.Trim())
		}
		if m.Offer != nil {
			return m.Offer, hints, nil
		}
	}
}

// Receive waits for the peer's offer and, if the user accepts it, stores it.
// The caller should pass an error on to Refuse.
func Receive(ctx context.Context, sess *rendezvous.Session, opts ReceiveOptions) error {
	off, hints, err := awaitOffer(ctx, sess)
	if err != nil {
		return err
	}
	r := &receiver{sess: sess, hints: hints, opts: opts}
	switch {
	case off.Message != nil:
		return acceptText(ctx, sess, *off.Message, opts.Text)
	case off.File != nil:
		return r.file(ctx, off.File)
	case off.Directory != nil:
		return r.directory(ctx, off.Directory)
	}
	return errors.New("the other side offers something this version doesn't know")
}

type receiver struct {
	sess  *rendezvous.Session
	hints []transit.Hints
	opts  ReceiveOptions
}

func (r *receiver) status(format string, args ...any) {
	fmt.Fprintf(r.opts.Status, format+"\n", args...)
}

// destination is where an offer goes.
type destination struct {
	path    string
	replace bool        // the user agreed to replace the file there
	mode    os.FileMode // of that file
}

// permit works out where to put what the peer calls name, and gets the user's
// consent. It needs room for size bytes.
func (r *receiver) permit(ctx context.Context, name, what string, size uint64, isDir bool) (dest destination, err error) {
	dest, named, err := r.resolve(name, isDir)
	if err != nil {
		return dest, err
	}
	st, err := os.Lstat(dest.path)
	exists := err == nil
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return dest, err
	case exists && (isDir || !st.Mode().IsRegular()):
		return dest, fmt.Errorf("%w: %q already exists", ErrRejected, dest.path)
	case exists && r.opts.Accept && !named:
		return dest, fmt.Errorf("%w: %q already exists; name it with -o to replace it", ErrRejected, dest.path)
	}
	dir := filepath.Dir(dest.path)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return dest, fmt.Errorf("%w: there is no directory %q", ErrRejected, dir)
	}
	if st, err := os.Lstat(partialPath(dest.path)); err == nil && r.opts.Resume {
		size -= min(size, uint64(st.Size()))
	}
	if err := checkSpace(dir, size); err != nil {
		return dest, err
	}
	if exists {
		dest.replace, dest.mode = true, st.Mode().Perm()
	}

	if r.opts.Accept {
		r.status("Receiving %s into %q.", what, dest.path)
		return dest, nil
	}
	question := fmt.Sprintf("Receive %s into %q?", what, dest.path)
	if exists {
		question = fmt.Sprintf("Receive %s and REPLACE the existing %q?", what, dest.path)
	}
	ok, err := r.opts.Confirm(ctx, question, !exists)
	if err != nil {
		return dest, err
	}
	if !ok {
		return dest, ErrRejected
	}
	return dest, nil
}

// resolve combines the peer's name with the output option. named tells whether
// the user, rather than the peer, chose the final path.
func (r *receiver) resolve(name string, isDir bool) (dest destination, named bool, err error) {
	out := r.opts.Output
	if out != "" {
		st, err := os.Stat(out)
		if err != nil || !st.IsDir() {
			if !isDir && strings.HasSuffix(out, "/") {
				return dest, false, fmt.Errorf("%q is not a directory", out)
			}
			return destination{path: filepath.Clean(out)}, true, nil
		}
	}

	// Only ever use the last element, so the peer can't choose a directory. And
	// a name with invisible characters isn't what it seems to be.
	base := path.Base(name)
	if name == "" || base == "." || base == ".." || base == "/" || len(base) > maxName ||
		safe.Line(base) != base || strings.Contains(base, "\t") {
		return dest, false, fmt.Errorf("%w: the sender's name for it, %.*q, is not usable; choose one with -o", ErrRejected, maxName, name)
	}
	return destination{path: filepath.Join(out, base)}, false, nil
}

// connect accepts the offer and connects to the peer.
func (r *receiver) connect(ctx context.Context, res *resume) (*transit.RecordPipe, error) {
	key, err := transitKey(r.sess)
	if err != nil {
		return nil, err
	}
	tr, err := transit.New(transit.RoleReceiver, key, r.opts.Transit)
	if err != nil {
		return nil, err
	}
	defer tr.Close()
	for _, h := range r.hints {
		tr.AddPeerHints(h)
	}
	hints := tr.Hints()
	if err := send(ctx, r.sess, message{Transit: &hints}); err != nil {
		return nil, err
	}
	if err := send(ctx, r.sess, message{Answer: &answer{FileAck: "ok", Resume: res}}); err != nil {
		return nil, err
	}
	pipe, err := connect(ctx, r.sess, tr)
	if err != nil {
		return nil, err
	}
	r.status("Receiving from %s...", pipe.RemoteAddr())
	return pipe, nil
}

// stream receives the bytes from offset to size into w and hasher.
func (r *receiver) stream(pipe *transit.RecordPipe, w io.Writer, hasher hash.Hash, offset, size int64) error {
	bar := newProgress(r.opts.Progress, size, offset)
	defer bar.finish()
	return pipe.ReceiveTo(io.MultiWriter(w, hasher), size-offset, bar.set)
}

// confirm tells the peer that everything has been stored.
func confirm(pipe *transit.RecordPipe, hasher hash.Hash) error {
	if err := sendRecord(pipe, ack{Ack: "ok", SHA256: hex.EncodeToString(hasher.Sum(nil))}); err != nil {
		return fmt.Errorf("everything arrived, but the sender could not be told: %w", err)
	}
	return nil
}

func (r *receiver) toStdout(ctx context.Context, size int64) (err error) {
	pipe, err := r.connect(ctx, nil)
	if err != nil {
		return err
	}
	defer pipe.Close()
	defer closeOnCancel(ctx, pipe, &err)()
	hasher := sha256.New()
	if err := r.stream(pipe, r.opts.Stdout, hasher, 0, size); err != nil {
		return err
	}
	return confirm(pipe, hasher)
}

func (r *receiver) file(ctx context.Context, off *fileOffer) (err error) {
	if off.Filesize < 0 {
		return errors.New("the other side offers a file of negative size")
	}
	if r.opts.Stdout != nil {
		return r.toStdout(ctx, off.Filesize)
	}
	what := fmt.Sprintf("file %.*q (%s)", maxName, off.Filename, FormatBytes(off.Filesize))
	dest, err := r.permit(ctx, off.Filename, what, uint64(off.Filesize), false)
	if err != nil {
		return err
	}

	part, res, err := r.openPart(ctx, dest, off)
	if err != nil {
		return err
	}
	defer func() {
		switch kept := part.close(off.Resumable); kept {
		case "":
		case partialPath(dest.path):
			r.status("Kept what arrived in %q. Use --resume to continue.", kept)
		default:
			r.status("Kept what arrived in %q. To continue, rename it to %q and use --resume.", kept, partialPath(dest.path))
		}
	}()

	pipe, err := r.connect(ctx, res)
	if err != nil {
		return err
	}
	defer pipe.Close()
	defer closeOnCancel(ctx, pipe, &err)()

	if res != nil {
		var reply resumeReply
		if err := receiveRecord(pipe, &reply); err != nil {
			return err
		}
		if reply.Resume {
			r.status("Resuming at %s of %s.", FormatBytes(part.size), FormatBytes(off.Filesize))
		} else {
			// Keep it. It may belong to another file.
			r.status("%q is not the start of the offered file. Starting over.", part.path)
			fresh, err := createPart(dest)
			if err != nil {
				return err
			}
			part.f.Close()
			part = fresh
		}
	}
	if err := r.stream(pipe, part, part.hasher, part.size, off.Filesize); err != nil {
		return err
	}
	if err := part.store(dest); err != nil {
		return err
	}
	r.status("Saved %q.", dest.path)
	return confirm(pipe, part.hasher)
}

// openPart opens the file to receive into. When resuming, that is the partial
// file from last time, and the result asks the sender to skip that part.
func (r *receiver) openPart(ctx context.Context, dest destination, off *fileOffer) (*partFile, *resume, error) {
	if r.opts.Resume && !off.Resumable {
		r.status("The sender can't resume transfers. Starting over.")
	} else if r.opts.Resume {
		p, err := resumePart(ctx, dest, off.Filesize)
		if err == nil {
			return p, &resume{Offset: p.size, SHA256: hex.EncodeToString(p.hasher.Sum(nil))}, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if errors.Is(err, fs.ErrNotExist) {
			err = errors.New("there is no partial file to resume from")
		}
		r.status("Starting over: %v.", err)
	} else if partial := partialPath(dest.path); off.Resumable && exists(partial) {
		r.status("Another transfer left %q, or is still using it. To continue an interrupted one, use --resume.", partial)
	}
	p, err := createPart(dest)
	return p, nil, err
}

func (r *receiver) directory(ctx context.Context, off *directoryOffer) (err error) {
	if !strings.HasPrefix(off.Mode, "zipfile") || off.Zipsize < 0 || off.Numbytes < 0 || off.Numfiles < 0 {
		return fmt.Errorf("the other side offers a directory in a form this version doesn't know (%.50q)", off.Mode)
	}
	if r.opts.Stdout != nil {
		return r.toStdout(ctx, off.Zipsize)
	}
	what := fmt.Sprintf("directory %.*q (%d files, %s, %s packed)", maxName,
		off.Dirname, off.Numfiles, FormatBytes(off.Numbytes), FormatBytes(off.Zipsize))
	dest, err := r.permit(ctx, off.Dirname, what, uint64(off.Numbytes)+uint64(off.Zipsize), true)
	if err != nil {
		return err
	}
	dir := filepath.Dir(dest.path)
	tmp, err := tempFile(dir)
	if err != nil {
		return err
	}
	defer tmp.Close()

	pipe, err := r.connect(ctx, nil)
	if err != nil {
		return err
	}
	defer pipe.Close()
	defer closeOnCancel(ctx, pipe, &err)()

	hasher := sha256.New()
	if err := r.stream(pipe, tmp, hasher, 0, off.Zipsize); err != nil {
		return err
	}
	r.status("Unpacking...")
	unpacked := hiddenPath(dir)
	if err := unpackDirectory(ctx, tmp, off.Zipsize, unpacked, off.Numbytes, off.Numfiles); err != nil {
		return err
	}
	if err := moveNew(unpacked, dest.path); err != nil {
		return fmt.Errorf("could not create %q, so what arrived is in %q: %w", dest.path, unpacked, err)
	}
	r.status("Saved %q.", dest.path+"/")
	return confirm(pipe, hasher)
}
