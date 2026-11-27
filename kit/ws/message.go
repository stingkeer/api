package ws

import (
	"encoding/json"

	"github.com/gorilla/websocket"
)

// WebSocket message type and standard close code constants re-exported so
// callers do not need to import github.com/gorilla/websocket for common tasks.
const (
	TextMessage   = websocket.TextMessage
	BinaryMessage = websocket.BinaryMessage

	CloseNormalClosure     = websocket.CloseNormalClosure
	CloseGoingAway         = websocket.CloseGoingAway
	CloseProtocolError     = websocket.CloseProtocolError
	ClosePolicyViolation   = websocket.ClosePolicyViolation
	CloseMessageTooBig     = websocket.CloseMessageTooBig
	CloseInternalServerErr = websocket.CloseInternalServerErr
)

// Message represents a single inbound WebSocket message.
type Message struct {
	Type int
	Data []byte
}

// IsText reports whether this message is a UTF-8 text frame.
func (m Message) IsText() bool { return m.Type == TextMessage }

// IsBinary reports whether this message is a binary frame.
func (m Message) IsBinary() bool { return m.Type == BinaryMessage }

// Text returns the message payload as a string.
func (m Message) Text() string { return string(m.Data) }

// Bytes returns the raw message payload bytes.
func (m Message) Bytes() []byte { return m.Data }

// JSON unmarshals the message payload into v.
func (m Message) JSON(v any) error { return json.Unmarshal(m.Data, v) }
