package blocks

import (
	"path/filepath"
	"testing"
)

func TestBlockStopsSendAndUnblockRestoresIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "blocks.json")
	book, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := book.Block("PxA", "PxA"); err == nil {
		t.Fatal("self block")
	}
	if err := book.Block("PxA", "PxB"); err != nil {
		t.Fatal(err)
	}
	if err := book.Block("PxA", "PxC"); err != nil {
		t.Fatal(err)
	}
	if !book.OutgoingBlocked("PxA", "PxB") || book.OutgoingBlocked("PxB", "PxA") {
		t.Fatal("direction")
	}
	got := book.List("PxA")
	if len(got) != 2 || got[0] != "PxB" || got[1] != "PxC" {
		t.Fatalf("%v", got)
	}
	if err := book.Unblock("PxA", "PxB"); err != nil {
		t.Fatal(err)
	}
	if book.OutgoingBlocked("PxA", "PxB") {
		t.Fatal("still blocked")
	}
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.List("PxA")[0] != "PxC" {
		t.Fatal(again.List("PxA"))
	}
}
