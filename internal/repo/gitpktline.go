package repo

import (
	"bufio"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// Git pkt-line framing (Documentation/technical/pack-protocol.txt). Every
// packet is a 4-byte lowercase hex length that includes the length bytes
// themselves; "0000" is the flush packet. The maximum payload is 65515 bytes.
const (
	pktLenSize    = 4
	pktMaxPayload = 65520 - pktLenSize

	// side-band channels (Documentation/technical/sideband.txt)
	sidebandData     = 1
	sidebandProgress = 2
	sidebandError    = 3
)

var (
	errNotPktLine = errors.New("invalid pkt-line length")
	// pktFlush marks the "0000" flush packet; it is distinct from io.EOF so
	// callers can tell a protocol flush from a closed stream.
	pktFlush = errors.New("pkt-line flush packet")
)

// pktWriter emits pkt-line framed packets.
type pktWriter struct {
	w io.Writer
}

func newPktWriter(w io.Writer) *pktWriter {
	return &pktWriter{w: w}
}

// writePacket sends one framed packet. Payloads above the protocol maximum
// are split across several packets by the callers that allow it (side-band).
func (p *pktWriter) writePacket(payload []byte) error {
	if len(payload) > pktMaxPayload {
		return fmt.Errorf("pkt-line payload too large: %d bytes", len(payload))
	}
	var header [pktLenSize]byte
	hex.Encode(header[:], []byte{byte((len(payload) + pktLenSize) >> 8), byte(len(payload) + pktLenSize)})
	if _, err := p.w.Write(header[:]); err != nil {
		return err
	}
	_, err := p.w.Write(payload)
	return err
}

func (p *pktWriter) writeString(line string) error {
	return p.writePacket([]byte(line))
}

func (p *pktWriter) writeFlush() error {
	_, err := p.w.Write([]byte("0000"))
	return err
}

// pktReader parses pkt-line framed packets.
type pktReader struct {
	r *bufio.Reader
}

func newPktReader(r io.Reader) *pktReader {
	if b, ok := r.(*bufio.Reader); ok {
		return &pktReader{r: b}
	}
	return &pktReader{r: bufio.NewReader(r)}
}

// readPacket returns the payload of the next packet. A flush packet yields
// pktFlush; callers that expect more packets after a flush keep reading.
func (p *pktReader) readPacket() ([]byte, error) {
	var header [pktLenSize]byte
	if _, err := io.ReadFull(p.r, header[:]); err != nil {
		return nil, err
	}
	if string(header[:]) == "0000" {
		return nil, pktFlush
	}
	var length int
	for _, c := range header {
		length <<= 4
		switch {
		case c >= '0' && c <= '9':
			length |= int(c - '0')
		case c >= 'a' && c <= 'f':
			length |= int(c-'a') + 10
		default:
			return nil, errNotPktLine
		}
	}
	if length < pktLenSize {
		return nil, errNotPktLine
	}
	payload := make([]byte, length-pktLenSize)
	if _, err := io.ReadFull(p.r, payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// sidebandWriter multiplexes progress and pack data onto one stream using
// side-band packets (sideband.go in git).
type sidebandWriter struct {
	pkt     *pktWriter
	enabled bool
}

func newSidebandWriter(w io.Writer, enabled bool) *sidebandWriter {
	return &sidebandWriter{pkt: newPktWriter(w), enabled: enabled}
}

// writeBand sends payload on one channel, splitting it into packets that fit.
func (s *sidebandWriter) writeBand(channel byte, payload []byte) error {
	if !s.enabled {
		if channel != sidebandData {
			return nil // progress and errors are dropped without side-band
		}
		_, err := s.pkt.w.Write(payload)
		return err
	}
	for len(payload) > 0 {
		chunk := payload
		if len(chunk) > pktMaxPayload-1 {
			chunk = chunk[:pktMaxPayload-1]
		}
		if err := s.pkt.writePacket(append([]byte{channel}, chunk...)); err != nil {
			return err
		}
		payload = payload[len(chunk):]
	}
	return nil
}

// progress reports a side-band progress message (channel 2).
func (s *sidebandWriter) progress(format string, args ...any) error {
	line := fmt.Sprintf(format, args...)
	if line == "" || line[len(line)-1] != '\n' {
		line += "\n"
	}
	return s.writeBand(sidebandProgress, []byte(line))
}
