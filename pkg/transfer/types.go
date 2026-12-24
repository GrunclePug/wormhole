package transfer

// OfferMsg represents the top-level offer message envelope.
type OfferMsg struct {
	Offer OfferPayload `json:"offer"`
}

// OfferPayload holds one of message, file, or directory.
type OfferPayload struct {
	Message   *string           `json:"message,omitempty"`
	File      *FilePayload      `json:"file,omitempty"`
	Directory *DirectoryPayload `json:"directory,omitempty"`
}

// FilePayload describes a single file transfer.
type FilePayload struct {
	Filename string `json:"filename"`
	Filesize int64  `json:"filesize"`
}

// DirectoryPayload describes a whole directory transfer.
type DirectoryPayload struct {
	Mode     string `json:"mode"` // typically "zipfile/deflated"
	Dirname  string `json:"dirname"`
	ZipSize  int64  `json:"zipsize"`
	NumBytes int64  `json:"numbytes"`
	NumFiles int    `json:"numfiles"`
}

// AnswerMsg represents the recipient's response to an offer.
type AnswerMsg struct {
	Answer AnswerPayload `json:"answer"`
}

// AnswerPayload contains acknowledgement for text or file transfer.
type AnswerPayload struct {
	MessageAck   string `json:"message_ack,omitempty"`
	FileAck      string `json:"file_ack,omitempty"`
	ResumeOffset int64  `json:"resume_offset,omitempty"`
}

// TransitAckMsg is the final confirmation record sent through the Transit pipe.
type TransitAckMsg struct {
	Ack    string `json:"ack"`
	SHA256 string `json:"sha256,omitempty"`
}
