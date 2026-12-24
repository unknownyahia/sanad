package main

import (
	"path/filepath"
	"testing"

	"sanad.internal/internal/ledger"
)

// make recover gives short paths, and the first look leaves a copy of the ledger under one of them.
// Git works in folders of its own, so without places the second look would not find that copy.
func TestAShortPathLeadsToTheSameCopyOfTheLedger(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	store := filepath.Join(home, "store", "ledger.git")
	if err := ledger.Create(t.Context(), store, "lab"); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Open(t.Context(), "work/ledger.git", store, "lab"); err != nil {
		t.Fatal(err)
	}
	short := []string{"store/ledger.git", "work/ledger.git"}
	if _, err := ledger.Newest(t.Context(), short); err == nil {
		t.Fatal("Git has found the short paths, so this test shows nothing")
	}
	full, err := places(short...)
	if err != nil {
		t.Fatal(err)
	}
	if newest, err := ledger.Newest(t.Context(), full); err != nil || newest != store {
		t.Fatalf("the newest copy is %q, %v", newest, err)
	}
}

func TestAnAddressOnAnotherComputerStaysAsItIs(t *testing.T) {
	const address = "sanad@store.example:recovery/ledger.git"
	if found, err := places(address); err != nil || len(found) != 1 || found[0] != address {
		t.Fatalf("%v, %v", found, err)
	}
	if found, err := places("a folder"); err == nil {
		t.Fatalf("%v is no address, and was not refused", found)
	}
}
