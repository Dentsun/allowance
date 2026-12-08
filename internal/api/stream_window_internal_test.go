package api

import (
	"encoding/binary"
	"testing"

	"github.com/google/uuid"
)

func TestStreamActivity_WindowStartIsTwoSecondsBeforeWithTheRestZero(t *testing.T) {
	const at = 1_765_000_000_123
	id, err := uuid.NewV7()
	if err != nil {
		t.Fatal(err)
	}
	var stamp [8]byte
	binary.BigEndian.PutUint64(stamp[:], at)
	copy(id[:6], stamp[2:])
	start := windowStart(id)
	if got := uuidv7Millis(start); got != at-2000 {
		t.Fatalf("window start at %d ms, want %d", got, at-2000)
	}
	for i, b := range start[6:] {
		if b != 0 {
			t.Fatalf("byte %d is %#x, want 0", 6+i, b)
		}
	}
	if windowStart(uuid.Nil) != uuid.Nil {
		t.Fatal("a nil cursor must start at the nil uuid, not wrap around")
	}
}
