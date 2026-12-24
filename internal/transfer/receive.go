package transfer

import (
	"context"
	"crypto/rand"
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
	"github.com/grunclepug/wormhole/internal/transit"
)

// partialSuffix marks what is left of an interrupted transfer.
const partialSuffix = ".wormhole-part"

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
		Refuse(ctx, sess, "expected a text message")
		return errors.New("the other side is sending something other than text")
	}
	return acceptText(ctx, sess, *off.Message, accept)
}

func acceptText(ctx context.Context, sess *rendezvous.Session, text string, accept func(string) error) error {
	if err := accept(text); err != nil {
		Refuse(ctx, sess, "could not store the message")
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
		if m.Transit != nil {
			hints = append(hints, *m.Transit)
		}
		if m.Offer != nil {
			return m.Offer, hints, nil
		}
	}
}

// Receive waits for the peer's offer and, if the user accepts it, stores it.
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
	Refuse(ctx, sess, "unknown offer type")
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
	replace bool // the user agreed to replace the file there
}

// permit works out where to put what the peer calls name, and gets the user's
// consent. If it returns an error, the peer has been told.
func (r *receiver) permit(ctx context.Context, name, what string, isDir bool) (dest destination, err error) {
	defer func() {
		if err != nil {
			Refuse(ctx, r.sess, ErrRejected.Error())
		}
	}()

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
	if st, err := os.Stat(filepath.Dir(dest.path)); err != nil || !st.IsDir() {
		return dest, fmt.Errorf("%w: there is no directory %q", ErrRejected, filepath.Dir(dest.path))
	}
	dest.replace = exists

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

	// Only ever use the last element, so the peer can't choose a directory.
	base := path.Base(name)
	if name == "" || base == "." || base == ".." || base == "/" || len(base) > 255 ||
		strings.ContainsFunc(base, func(c rune) bool { return c < ' ' || c == 0x7f }) {
		return dest, false, fmt.Errorf("%w: the sender's name for it, %q, is not usable; choose one with -o", ErrRejected, name)
	}
	return destination{path: filepath.Join(out, base)}, false, nil
}

// connect accepts the offer and connects to the peer.
func (r *receiver) connect(ctx context.Context, res *resume) (*transit.RecordPipe, error) {
	key, err := transitKey(r.sess)
	if err != nil {
		return nil, err
	}
	tr, err := transit.New(transit.RoleReceiver, key, r.sess.Side(), r.opts.Transit)
	if err != nil {
		Refuse(ctx, r.sess, "could not set up the transfer")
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
	pipe, err := tr.Connect(ctx)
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
		Refuse(ctx, r.sess, "invalid size")
		return errors.New("the other side offers a file of negative size")
	}
	if r.opts.Stdout != nil {
		return r.toStdout(ctx, off.Filesize)
	}
	dest, err := r.permit(ctx, off.Filename, fmt.Sprintf("file %q (%s)", off.Filename, FormatBytes(off.Filesize)), false)
	if err != nil {
		return err
	}

	part, res, err := r.openPart(dest.path, off)
	if err != nil {
		Refuse(ctx, r.sess, "could not create the file")
		return err
	}
	// Unless the file makes it to dest, keep what a later --resume can use.
	defer func() {
		part.f.Close()
		if err == nil {
			return
		}
		if off.Resumable && part.size > 0 && os.Rename(part.path, dest.path+partialSuffix) == nil {
			r.status("Kept what arrived in %q. Use --resume to continue.", dest.path+partialSuffix)
			return
		}
		_ = os.Remove(part.path)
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
			r.status("What is here is not the start of the offered file. Starting over.")
			if err := part.reset(); err != nil {
				return err
			}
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

// partFile is a file on its way in. It has a random name in the directory it
// is meant for until it is complete.
type partFile struct {
	f      *os.File
	path   string    // f.Name() may be out of date
	size   int64     // bytes written
	hasher hash.Hash // over those bytes, once stream has passed them on
}

func (p *partFile) Write(b []byte) (int, error) {
	n, err := p.f.Write(b)
	p.size += int64(n)
	return n, err
}

func (p *partFile) reset() error {
	p.hasher.Reset()
	p.size = 0
	if err := p.f.Truncate(0); err != nil {
		return err
	}
	_, err := p.f.Seek(0, io.SeekStart)
	return err
}

// store moves the finished file into place.
func (p *partFile) store(dest destination) error {
	// The sender may delete its copy once we confirm.
	if err := p.f.Sync(); err != nil {
		return err
	}
	if !dest.replace {
		if _, err := os.Lstat(dest.path); err == nil {
			return fmt.Errorf("%q appeared during the transfer", dest.path)
		}
	}
	if err := os.Rename(p.path, dest.path); err != nil {
		return err
	}
	_ = os.Remove(dest.path + partialSuffix) // out of date now, if it exists
	return nil
}

// openPart creates the file to receive into. When resuming, it starts out as
// the partial file from last time, and the result asks the sender to skip that.
func (r *receiver) openPart(dest string, off *fileOffer) (*partFile, *resume, error) {
	p := &partFile{
		path:   filepath.Join(filepath.Dir(dest), ".wormhole-"+strings.ToLower(rand.Text())+".part"),
		hasher: sha256.New(),
	}

	if r.opts.Resume {
		partial := dest + partialSuffix
		st, err := os.Lstat(partial)
		switch {
		case err != nil:
			r.status("There is no partial file to resume from. Starting over.")
		case !off.Resumable:
			r.status("The sender can't resume transfers. Starting over.")
		case !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > off.Filesize:
			r.status("The partial file doesn't fit the offered one. Starting over.")
		default:
			if p.f, err = os.OpenFile(partial, os.O_RDWR, 0); err != nil {
				return nil, nil, err
			}
			p.size, err = io.Copy(p.hasher, p.f)
			if err == nil {
				// From here on, no other transfer can resume from it too.
				err = os.Rename(partial, p.path)
			}
			if err != nil {
				p.f.Close()
				return nil, nil, err
			}
			return p, &resume{Offset: p.size, SHA256: hex.EncodeToString(p.hasher.Sum(nil))}, nil
		}
	}

	f, err := os.OpenFile(p.path, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return nil, nil, err
	}
	p.f = f
	return p, nil, nil
}

func (r *receiver) directory(ctx context.Context, off *directoryOffer) (err error) {
	if !strings.HasPrefix(off.Mode, "zipfile") || off.Zipsize < 0 || off.Numbytes < 0 || off.Numfiles < 0 {
		Refuse(ctx, r.sess, "unknown mode")
		return fmt.Errorf("the other side offers a directory in a form this version doesn't know (%q)", off.Mode)
	}
	if r.opts.Stdout != nil {
		return r.toStdout(ctx, off.Zipsize)
	}
	dest, err := r.permit(ctx, off.Dirname, fmt.Sprintf("directory %q (%d files, %s, %s packed)",
		off.Dirname, off.Numfiles, FormatBytes(off.Numbytes), FormatBytes(off.Zipsize)), true)
	if err != nil {
		return err
	}
	tmp, err := tempFile()
	if err != nil {
		Refuse(ctx, r.sess, "could not create a temporary file")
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
	if err := unpackDirectory(tmp, off.Zipsize, dest.path, off.Numbytes); err != nil {
		return err
	}
	r.status("Saved %q.", dest.path+"/")
	return confirm(pipe, hasher)
}
