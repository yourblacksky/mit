package chunker

import (
	"bytes"
	"io"
	"math/rand"
	"testing"
)

func TestRoundTripAndBounds(t *testing.T) {
	data := make([]byte, 8<<20)
	if _, err := rand.New(rand.NewSource(42)).Read(data); err != nil {
		t.Fatal(err)
	}
	s, err := New(bytes.NewReader(data), Config{})
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	var chunks int
	for {
		chunk, err := s.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(chunk) > DefaultMax {
			t.Fatalf("chunk too large: %d", len(chunk))
		}
		got = append(got, chunk...)
		chunks++
	}
	if !bytes.Equal(got, data) {
		t.Fatal("split chunks do not reconstruct input")
	}
	if chunks < 4 {
		t.Fatalf("unexpectedly few chunks: %d", chunks)
	}
}

func TestInsertionKeepsMostChunks(t *testing.T) {
	data := make([]byte, 8<<20)
	_, _ = rand.New(rand.NewSource(7)).Read(data)
	inserted := append(append([]byte{}, data[:2<<20]...), append([]byte("inserted bytes"), data[2<<20:]...)...)
	a := chunkIDs(t, data)
	b := chunkIDs(t, inserted)
	common := 0
	for id := range a {
		if b[id] {
			common++
		}
	}
	if common < len(a)/2 {
		t.Fatalf("CDC retained only %d/%d chunks after insertion", common, len(a))
	}
}

func chunkIDs(t *testing.T, data []byte) map[string]bool {
	t.Helper()
	s, err := New(bytes.NewReader(data), Config{})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for {
		chunk, err := s.Next()
		if err == io.EOF {
			return ids
		}
		if err != nil {
			t.Fatal(err)
		}
		ids[string(chunk)] = true
	}
}
