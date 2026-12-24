package transfer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

var (
	ErrUserRejected = errors.New("transfer: transfer rejected by user")
)

// ReceiveOptions configures receive behavior.
type ReceiveOptions struct {
	ToStdout       bool
	AcceptFile     bool
	Resume         bool
	OutputOverride string
	TransitRelay   string
	StdinReader    io.Reader
	Stdout         io.Writer
	Stderr         io.Writer
}

// Receive runs the receiver protocol, handling incoming text, files, directories, or pipe streams.
func Receive(ctx context.Context, sess *rendezvous.Session, opts ReceiveOptions) error {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.StdinReader == nil {
		opts.StdinReader = os.Stdin
	}

	transitKey, err := sess.DeriveKey(rendezvous.DefaultAppID+"/transit-key", 32)
	if err != nil {
		return fmt.Errorf("deriving transit key: %w", err)
	}

	tr, err := transit.NewTransit(transit.RoleReceiver, transitKey, sess.Side(), opts.TransitRelay)
	if err != nil {
		return fmt.Errorf("creating transit: %w", err)
	}
	if err := tr.StartListener(); err != nil {
		return fmt.Errorf("starting transit listener: %w", err)
	}
	defer tr.CloseListener()

	for {
		msgBytes, err := sess.ReceiveAppMessage(ctx)
		if err != nil {
			return fmt.Errorf("receiving app message: %w", err)
		}

		var raw map[string]any
		if err := json.Unmarshal(msgBytes, &raw); err != nil {
			continue
		}

		// Handle incoming transit hints from sender
		if trRaw, ok := raw["transit"].(map[string]any); ok {
			if hints, ok := trRaw["hints-v1"].([]any); ok {
				tr.AddPeerHints(hints)
			}
		}

		// Handle offer
		if offerRaw, ok := raw["offer"].(map[string]any); ok {
			offerJSON, _ := json.Marshal(OfferMsg{Offer: parseOfferPayload(offerRaw)})
			var offer OfferMsg
			_ = json.Unmarshal(offerJSON, &offer)

			if offer.Offer.Message != nil {
				// Text message
				msg := *offer.Offer.Message
				fmt.Fprintln(opts.Stdout, msg)

				ackBytes, _ := json.Marshal(AnswerMsg{
					Answer: AnswerPayload{MessageAck: "ok"},
				})
				_ = sess.SendAppMessage(ctx, ackBytes)
				return sess.Close(ctx, "happy")
			}

			if offer.Offer.File != nil {
				return receiveFile(ctx, sess, tr, offer.Offer.File, opts)
			}

			if offer.Offer.Directory != nil {
				return receiveDirectory(ctx, sess, tr, offer.Offer.Directory, opts)
			}
		}
	}
}

func parseOfferPayload(m map[string]any) OfferPayload {
	var p OfferPayload
	if msg, ok := m["message"].(string); ok {
		p.Message = &msg
	}
	if f, ok := m["file"].(map[string]any); ok {
		fn, _ := f["filename"].(string)
		fs, _ := f["filesize"].(float64)
		p.File = &FilePayload{Filename: fn, Filesize: int64(fs)}
	}
	if d, ok := m["directory"].(map[string]any); ok {
		mode, _ := d["mode"].(string)
		dirname, _ := d["dirname"].(string)
		zs, _ := d["zipsize"].(float64)
		nb, _ := d["numbytes"].(float64)
		nf, _ := d["numfiles"].(float64)
		p.Directory = &DirectoryPayload{
			Mode:     mode,
			Dirname:  dirname,
			ZipSize:  int64(zs),
			NumBytes: int64(nb),
			NumFiles: int(nf),
		}
	}
	return p
}

func receiveFile(ctx context.Context, sess *rendezvous.Session, tr *transit.Transit, fp *FilePayload, opts ReceiveOptions) error {
	destName := fp.Filename
	if opts.OutputOverride != "" {
		destName = opts.OutputOverride
	}

	var resumeOffset int64
	if opts.Resume && !opts.ToStdout {
		checkPath := destName
		if fi, err := os.Stat(checkPath); err == nil && fi.Size() > 0 && fi.Size() < fp.Filesize {
			resumeOffset = fi.Size()
		} else if fi, err := os.Stat(destName + ".tmp"); err == nil && fi.Size() > 0 && fi.Size() < fp.Filesize {
			checkPath = destName + ".tmp"
			resumeOffset = fi.Size()
		}
	}

	if resumeOffset > 0 {
		if opts.Stderr != nil && !opts.ToStdout {
			fmt.Fprintf(opts.Stderr, "Resuming file transfer (%s / %s, %.1f%%) into: %s\n",
				FormatBytes(resumeOffset), FormatBytes(fp.Filesize), float64(resumeOffset)/float64(fp.Filesize)*100.0, destName)
		}
	} else {
		if opts.Stderr != nil && !opts.ToStdout {
			fmt.Fprintf(opts.Stderr, "Receiving file (%s) into: %s\n", FormatBytes(fp.Filesize), destName)
		}
		if !opts.ToStdout {
			if err := confirmOverwrite(destName, opts); err != nil {
				return err
			}
		}
	}

	// Send transit hints and acceptance answer (including resume offset)
	if err := sendAcceptance(ctx, sess, tr, resumeOffset); err != nil {
		return err
	}

	if opts.Stderr != nil {
		fmt.Fprintln(opts.Stderr, "Connecting transit...")
	}

	pipe, err := tr.Connect(ctx)
	if err != nil {
		return fmt.Errorf("transit connection failed: %w", err)
	}
	defer pipe.Close()

	if opts.Stderr != nil {
		fmt.Fprintf(opts.Stderr, "Receiving via (%s)...\n", pipe.Describe())
	}

	var targetWriter io.Writer
	var tmpPath string
	var outFile *os.File

	if opts.ToStdout {
		targetWriter = opts.Stdout
	} else {
		tmpPath = destName + ".tmp"
		if resumeOffset > 0 {
			if _, err := os.Stat(destName); err == nil && destName != tmpPath {
				_ = os.Rename(destName, tmpPath)
			}
			outFile, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
		} else {
			outFile, err = os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
		}
		if err != nil {
			return fmt.Errorf("creating output file %s: %w", tmpPath, err)
		}
		targetWriter = outFile
	}

	bytesToReceive := fp.Filesize - resumeOffset
	bar := NewProgressBar(opts.Stderr, fp.Filesize, opts.Stderr == nil)
	if resumeOffset > 0 {
		bar.Update(resumeOffset)
	}
	_, err = pipe.StreamTo(targetWriter, bytesToReceive, func(received int64) {
		bar.Update(resumeOffset + received)
	})
	bar.Finish()

	if outFile != nil {
		_ = outFile.Close()
	}

	if err != nil {
		if tmpPath != "" && resumeOffset == 0 {
			_ = os.Remove(tmpPath)
		}
		return fmt.Errorf("receiving stream: %w", err)
	}

	// Compute full SHA-256 of the resulting complete file
	var fullHash []byte
	if tmpPath != "" {
		f, err := os.Open(tmpPath)
		if err != nil {
			return fmt.Errorf("opening file for hash verification: %w", err)
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			_ = f.Close()
			return fmt.Errorf("hashing file: %w", err)
		}
		_ = f.Close()
		fullHash = h.Sum(nil)
	}

	// Send transit ack with full file hash
	ackMsg := TransitAckMsg{
		Ack:    "ok",
		SHA256: hex.EncodeToString(fullHash),
	}
	ackBytes, _ := json.Marshal(ackMsg)
	if err := pipe.SendRecord(ackBytes); err != nil {
		return fmt.Errorf("sending transit confirmation: %w", err)
	}

	if tmpPath != "" {
		if err := os.Rename(tmpPath, destName); err != nil {
			return fmt.Errorf("renaming temp file: %w", err)
		}
		if opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "Received file written to: %s\n", destName)
		}
	}

	return sess.Close(ctx, "happy")
}

func receiveDirectory(ctx context.Context, sess *rendezvous.Session, tr *transit.Transit, dp *DirectoryPayload, opts ReceiveOptions) error {
	destName := dp.Dirname
	if opts.OutputOverride != "" {
		destName = opts.OutputOverride
	}

	if opts.Stderr != nil && !opts.ToStdout {
		fmt.Fprintf(opts.Stderr, "Receiving directory (%s, %d files) into: %s/\n",
			FormatBytes(dp.ZipSize), dp.NumFiles, destName)
	}

	if !opts.ToStdout {
		if err := confirmOverwrite(destName, opts); err != nil {
			return err
		}
	}

	if err := sendAcceptance(ctx, sess, tr, 0); err != nil {
		return err
	}

	if opts.Stderr != nil {
		fmt.Fprintln(opts.Stderr, "Connecting transit...")
	}

	pipe, err := tr.Connect(ctx)
	if err != nil {
		return fmt.Errorf("transit connection failed: %w", err)
	}
	defer pipe.Close()

	if opts.ToStdout {
		// If stdout pipe requested, stream raw zip archive to stdout
		bar := NewProgressBar(opts.Stderr, dp.ZipSize, opts.Stderr == nil)
		dataHash, err := pipe.StreamTo(opts.Stdout, dp.ZipSize, bar.Update)
		bar.Finish()
		if err != nil {
			return err
		}
		ackMsg := TransitAckMsg{
			Ack:    "ok",
			SHA256: hex.EncodeToString(dataHash),
		}
		ackBytes, _ := json.Marshal(ackMsg)
		_ = pipe.SendRecord(ackBytes)
		return sess.Close(ctx, "happy")
	}

	// Buffer zip into temporary file
	tmpZip, err := os.CreateTemp("", "wormhole-rx-*.zip")
	if err != nil {
		return fmt.Errorf("creating temp file for zip archive: %w", err)
	}
	defer func() {
		_ = tmpZip.Close()
		_ = os.Remove(tmpZip.Name())
	}()

	bar := NewProgressBar(opts.Stderr, dp.ZipSize, opts.Stderr == nil)
	dataHash, err := pipe.StreamTo(tmpZip, dp.ZipSize, bar.Update)
	bar.Finish()
	if err != nil {
		return fmt.Errorf("receiving zip archive: %w", err)
	}

	// Send transit confirmation ack
	ackMsg := TransitAckMsg{
		Ack:    "ok",
		SHA256: hex.EncodeToString(dataHash),
	}
	ackBytes, _ := json.Marshal(ackMsg)
	if err := pipe.SendRecord(ackBytes); err != nil {
		return fmt.Errorf("sending transit confirmation: %w", err)
	}

	if opts.Stderr != nil {
		fmt.Fprintln(opts.Stderr, "Unpacking archive...")
	}

	if err := UnpackDirectoryZip(tmpZip, dp.ZipSize, destName); err != nil {
		return fmt.Errorf("unpacking directory zip: %w", err)
	}

	if opts.Stderr != nil {
		fmt.Fprintf(opts.Stderr, "Received files written to: %s/\n", destName)
	}

	return sess.Close(ctx, "happy")
}

func sendAcceptance(ctx context.Context, sess *rendezvous.Session, tr *transit.Transit, resumeOffset int64) error {
	hintsMsg := map[string]any{
		"transit": tr.GetConnectionHints(),
	}
	hBytes, _ := json.Marshal(hintsMsg)
	if err := sess.SendAppMessage(ctx, hBytes); err != nil {
		return fmt.Errorf("sending transit hints: %w", err)
	}

	ansMsg := AnswerMsg{
		Answer: AnswerPayload{
			FileAck:      "ok",
			ResumeOffset: resumeOffset,
		},
	}
	ansBytes, _ := json.Marshal(ansMsg)
	if err := sess.SendAppMessage(ctx, ansBytes); err != nil {
		return fmt.Errorf("sending file acceptance answer: %w", err)
	}

	return nil
}

func confirmOverwrite(path string, opts ReceiveOptions) error {
	if _, err := os.Stat(path); err == nil {
		if opts.AcceptFile {
			return nil
		}
		if opts.Stderr != nil {
			fmt.Fprintf(opts.Stderr, "Target %q already exists. Overwrite? (y/N): ", path)
		}
		reader := bufio.NewReader(opts.StdinReader)
		line, _ := reader.ReadString('\n')
		line = strings.TrimSpace(line)
		if !strings.EqualFold(line, "y") && !strings.EqualFold(line, "yes") {
			return ErrUserRejected
		}
	}
	return nil
}
