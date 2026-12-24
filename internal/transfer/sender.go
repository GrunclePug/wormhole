package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/grunclepug/wormhole/internal/rendezvous"
	"github.com/grunclepug/wormhole/internal/transit"
)

var (
	ErrRemoteRejected = errors.New("transfer: remote peer rejected offer")
	ErrChecksumFailed = errors.New("transfer: verification hash mismatch from remote peer")
)

// SendText sends a one-shot text string through the Wormhole without creating a Transit connection.
func SendText(ctx context.Context, sess *rendezvous.Session, text string) error {
	offer := OfferMsg{
		Offer: OfferPayload{
			Message: &text,
		},
	}
	offerBytes, err := json.Marshal(offer)
	if err != nil {
		return err
	}

	if err := sess.SendAppMessage(ctx, offerBytes); err != nil {
		return fmt.Errorf("sending text offer: %w", err)
	}

	respBytes, err := sess.ReceiveAppMessage(ctx)
	if err != nil {
		return fmt.Errorf("waiting for text ack: %w", err)
	}

	var answer AnswerMsg
	if err := json.Unmarshal(respBytes, &answer); err != nil {
		return fmt.Errorf("parsing text answer: %w", err)
	}

	if answer.Answer.MessageAck != "ok" {
		return fmt.Errorf("%w: remote says %q", ErrRemoteRejected, answer.Answer.MessageAck)
	}

	return sess.Close(ctx, "happy")
}

// SendFile sends a single file through the Wormhole and Transit connection.
func SendFile(ctx context.Context, sess *rendezvous.Session, transitRelay, filePath string, stderr io.Writer) error {
	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("opening source file %s: %w", filePath, err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}

	filename := filepath.Base(filePath)
	filesize := st.Size()

	offer := OfferMsg{
		Offer: OfferPayload{
			File: &FilePayload{
				Filename: filename,
				Filesize: filesize,
			},
		},
	}

	return sendPayloadStream(ctx, sess, transitRelay, offer, f, filesize, stderr)
}

// SendDirectory compresses and sends an entire directory through the Wormhole and Transit connection.
func SendDirectory(ctx context.Context, sess *rendezvous.Session, transitRelay, dirPath string, stderr io.Writer) error {
	if stderr != nil {
		fmt.Fprintln(stderr, "Building zipfile...")
	}
	tempZip, zipSize, numBytes, numFiles, err := PackDirectoryZip(dirPath)
	if err != nil {
		return fmt.Errorf("packing directory: %w", err)
	}
	defer func() {
		_ = tempZip.Close()
		_ = os.Remove(tempZip.Name())
	}()

	dirname := filepath.Base(filepath.Clean(dirPath))
	offer := OfferMsg{
		Offer: OfferPayload{
			Directory: &DirectoryPayload{
				Mode:     "zipfile/deflated",
				Dirname:  dirname,
				ZipSize:  zipSize,
				NumBytes: numBytes,
				NumFiles: numFiles,
			},
		},
	}

	return sendPayloadStream(ctx, sess, transitRelay, offer, tempZip, zipSize, stderr)
}

// SendStream sends an io.Reader of known size through the Wormhole and Transit connection.
func SendStream(ctx context.Context, sess *rendezvous.Session, transitRelay string, r io.Reader, filename string, filesize int64, stderr io.Writer) error {
	offer := OfferMsg{
		Offer: OfferPayload{
			File: &FilePayload{
				Filename: filename,
				Filesize: filesize,
			},
		},
	}
	return sendPayloadStream(ctx, sess, transitRelay, offer, r, filesize, stderr)
}

// SendStdin buffers stdin into a temporary file and sends it through the Wormhole.
func SendStdin(ctx context.Context, sess *rendezvous.Session, transitRelay string, stderr io.Writer) error {
	if stderr != nil {
		if isTerminal(os.Stdin) {
			fmt.Fprintln(stderr, "Reading payload from stdin (press Ctrl+D when finished)...")
		} else {
			fmt.Fprintln(stderr, "Reading payload from stdin...")
		}
	}
	tmp, err := os.CreateTemp("", "wormhole-stdin-*")
	if err != nil {
		return fmt.Errorf("creating temp file for stdin: %w", err)
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()

	n, err := io.Copy(tmp, os.Stdin)
	if err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}

	return SendStream(ctx, sess, transitRelay, tmp, "stdin", n, stderr)
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

func sendPayloadStream(ctx context.Context, sess *rendezvous.Session, transitRelay string, offer OfferMsg, r io.Reader, totalBytes int64, stderr io.Writer) error {
	transitKey, err := sess.DeriveKey(rendezvous.DefaultAppID+"/transit-key", 32)
	if err != nil {
		return fmt.Errorf("deriving transit key: %w", err)
	}

	ts, err := transit.NewTransit(transit.RoleSender, transitKey, sess.Side(), transitRelay)
	if err != nil {
		return fmt.Errorf("creating transit: %w", err)
	}
	if err := ts.StartListener(); err != nil {
		return fmt.Errorf("starting transit listener: %w", err)
	}
	defer ts.CloseListener()

	// Send transit hints
	hintsMsg := map[string]any{
		"transit": ts.GetConnectionHints(),
	}
	hBytes, _ := json.Marshal(hintsMsg)
	if err := sess.SendAppMessage(ctx, hBytes); err != nil {
		return fmt.Errorf("sending transit hints: %w", err)
	}

	// Send file/dir offer
	offerBytes, err := json.Marshal(offer)
	if err != nil {
		return err
	}
	if err := sess.SendAppMessage(ctx, offerBytes); err != nil {
		return fmt.Errorf("sending offer: %w", err)
	}

	// Wait for peer transit hints and answer
	var resumeOffset int64
	for {
		peerMsgBytes, err := sess.ReceiveAppMessage(ctx)
		if err != nil {
			return fmt.Errorf("waiting for peer response: %w", err)
		}

		var raw map[string]any
		if err := json.Unmarshal(peerMsgBytes, &raw); err != nil {
			continue
		}

		if tr, ok := raw["transit"].(map[string]any); ok {
			if hints, ok := tr["hints-v1"].([]any); ok {
				ts.AddPeerHints(hints)
			}
		}

		if ans, ok := raw["answer"].(map[string]any); ok {
			if ans["file_ack"] != "ok" {
				return fmt.Errorf("%w: remote says %v", ErrRemoteRejected, ans)
			}
			if ro, ok := ans["resume_offset"].(float64); ok && int64(ro) > 0 {
				resumeOffset = int64(ro)
			}
			break
		}
	}

	var fullFileHash []byte
	if seeker, ok := r.(io.ReadSeeker); ok {
		// Calculate full file hash
		currPos, _ := seeker.Seek(0, io.SeekCurrent)
		_, _ = seeker.Seek(0, io.SeekStart)
		h := sha256.New()
		_, _ = io.Copy(h, r)
		fullFileHash = h.Sum(nil)
		_, _ = seeker.Seek(currPos, io.SeekStart)

		if resumeOffset > 0 {
			if _, err := seeker.Seek(resumeOffset, io.SeekStart); err != nil {
				return fmt.Errorf("seeking to resume offset: %w", err)
			}
			if stderr != nil {
				fmt.Fprintf(stderr, "Resuming file transfer from offset %s (%.1f%%)\n",
					FormatBytes(resumeOffset), float64(resumeOffset)/float64(totalBytes)*100.0)
			}
		}
	}

	if stderr != nil {
		fmt.Fprintln(stderr, "Connecting transit...")
	}

	pipe, err := ts.Connect(ctx)
	if err != nil {
		return fmt.Errorf("transit connection failed: %w", err)
	}
	defer pipe.Close()

	if stderr != nil {
		fmt.Fprintf(stderr, "Sending via (%s)...\n", pipe.Describe())
	}

	bar := NewProgressBar(stderr, totalBytes, stderr == nil)
	if resumeOffset > 0 {
		bar.Update(resumeOffset)
	}
	sentHash, err := pipe.StreamFrom(r, 64*1024, func(sent int64) {
		bar.Update(resumeOffset + sent)
	})
	bar.Finish()
	if err != nil {
		return fmt.Errorf("streaming transit records: %w", err)
	}

	if stderr != nil {
		fmt.Fprintln(stderr, "Transfer complete, waiting for confirmation...")
	}

	// Wait for Transit confirmation ack
	ackRecord, err := pipe.ReceiveRecord()
	if err != nil {
		return fmt.Errorf("waiting for transit ack: %w", err)
	}

	var ack TransitAckMsg
	if err := json.Unmarshal(ackRecord, &ack); err != nil {
		return fmt.Errorf("parsing transit ack: %w", err)
	}

	if ack.Ack != "ok" {
		return fmt.Errorf("remote reported failure: %s", ack.Ack)
	}

	expectedHash := sentHash
	if resumeOffset > 0 && fullFileHash != nil {
		expectedHash = fullFileHash
	}

	if ack.SHA256 != "" && ack.SHA256 != hex.EncodeToString(expectedHash) {
		return fmt.Errorf("%w: local %x != remote %s", ErrChecksumFailed, expectedHash, ack.SHA256)
	}

	if stderr != nil {
		fmt.Fprintln(stderr, "Confirmed by remote peer.")
	}

	return sess.Close(ctx, "happy")
}
