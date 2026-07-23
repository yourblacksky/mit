// Package chunker implements a deterministic content-defined chunker.
//
// It uses a gear rolling hash and the two-phase masks popularized by FastCDC.
// Boundaries depend on content rather than byte offsets, so insertions only
// invalidate nearby chunks.
package chunker

import (
	"bufio"
	"errors"
	"io"
)

const (
	DefaultMin = 64 << 10
	DefaultAvg = 256 << 10
	DefaultMax = 1 << 20
)

type Config struct {
	Min int
	Avg int
	Max int
}

type Splitter struct {
	r    *bufio.Reader
	cfg  Config
	gear [256]uint64
}

func New(r io.Reader, cfg Config) (*Splitter, error) {
	if cfg.Min == 0 {
		cfg = Config{Min: DefaultMin, Avg: DefaultAvg, Max: DefaultMax}
	}
	if cfg.Min < 64 || cfg.Min >= cfg.Avg || cfg.Avg >= cfg.Max {
		return nil, errors.New("chunk sizes must satisfy 64 <= min < avg < max")
	}
	s := &Splitter{r: bufio.NewReaderSize(r, cfg.Max), cfg: cfg}
	var seed uint64 = 0x9e3779b97f4a7c15
	for i := range s.gear {
		seed += 0x9e3779b97f4a7c15
		z := seed
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
		z = (z ^ (z >> 27)) * 0x94d049bb133111eb
		s.gear[i] = z ^ (z >> 31)
	}
	return s, nil
}

func (s *Splitter) Next() ([]byte, error) {
	buf, err := s.r.Peek(s.cfg.Max)
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(buf) == 0 {
		return nil, io.EOF
	}

	cut := s.findCut(buf)
	out := make([]byte, cut)
	if _, err := io.ReadFull(s.r, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Splitter) findCut(buf []byte) int {
	if len(buf) <= s.cfg.Min {
		return len(buf)
	}
	limit := len(buf)
	if limit > s.cfg.Max {
		limit = s.cfg.Max
	}
	normalBits := log2(uint(s.cfg.Avg))
	earlyMask := uint64(1<<(normalBits+1)) - 1
	lateBits := normalBits - 1
	if lateBits < 1 {
		lateBits = 1
	}
	lateMask := uint64(1<<lateBits) - 1

	var hash uint64
	i := s.cfg.Min
	normalEnd := s.cfg.Avg
	if normalEnd > limit {
		normalEnd = limit
	}
	for ; i < normalEnd; i++ {
		hash = (hash << 1) + s.gear[buf[i]]
		if hash&earlyMask == 0 {
			return i + 1
		}
	}
	for ; i < limit; i++ {
		hash = (hash << 1) + s.gear[buf[i]]
		if hash&lateMask == 0 {
			return i + 1
		}
	}
	return limit
}

func log2(v uint) uint {
	var n uint
	for v > 1 {
		v >>= 1
		n++
	}
	return n
}
