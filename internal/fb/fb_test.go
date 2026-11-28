package fb

import (
	"image"
	"testing"
)

func TestBatchNotifiesOnce(t *testing.T) {
	f := New()
	f.Resize(128, 64)
	s := f.Subscribe()
	defer s.Close()
	s.Take()
	select {
	case <-s.C:
	default:
	}
	f.BeginBatch()
	f.Update(image.Rect(0, 0, 64, 64), func([]byte, int) {})
	f.Update(image.Rect(64, 0, 128, 64), func([]byte, int) {})
	select {
	case <-s.C:
		t.Fatal("notified before EndBatch")
	default:
	}
	f.EndBatch()
	select {
	case <-s.C:
	default:
		t.Fatal("not notified after EndBatch")
	}
	if d, _ := s.Take(); len(d) != 2 {
		t.Fatalf("dirty = %v", d)
	}
}
