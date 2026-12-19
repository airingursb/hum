package api

import (
	"strings"
	"testing"
)

func TestNewRequiresIdemStore(t *testing.T) {
	defer func() {
		r := recover()
		msg, _ := r.(string)
		if !strings.Contains(msg, "Config.Idem is nil") {
			t.Fatalf("New without Idem: recover() = %v, want a panic naming Config.Idem", r)
		}
	}()
	New(Config{Core: newFakeCore(), Logger: quiet})
}

func TestNewMemoryIdem(t *testing.T) {
	s := New(Config{Core: newFakeCore(), Logger: quiet, MemoryIdem: true})
	if _, ok := s.idem.(*MemIdemStore); !ok {
		t.Fatalf("MemoryIdem: idem store is %T, want *MemIdemStore", s.idem)
	}
	shared := NewMemIdemStore(nil)
	s = New(Config{Core: newFakeCore(), Logger: quiet, Idem: shared})
	if s.idem != IdemStore(shared) {
		t.Fatal("New did not keep Config.Idem")
	}
}
