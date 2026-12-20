package tui

import (
	"strings"
	"testing"
)

func TestMaskAddresses(t *testing.T) {
	for in, want := range map[string]string{
		"postgresql://postgres:s3cret@db-prod-1.internal:5432/shop": "postgresql://po•••@db-prod-1.•••:5432/shop",
		"postgresql://ap@10.20.30.40:5432/shop":                     "postgresql://•••@10.20.•.•:5432/shop",
		"from 10.0.0.12:5432 to db1.internal:5433":                  "from 10.0.•.•:5432 to db1.•••:5433",
		"postgresql://appuser@localhost/shop":                       "postgresql://ap•••@loc•••/shop",
		"mysql://u@[::1]:3306":                                      "mysql://•••@[•••]:3306",
		"Catching up in 12:30, behind by 0 B":                       "Catching up in 12:30, behind by 0 B",
	} {
		got := MaskAddresses(in)
		if got != want {
			t.Errorf("MaskAddresses(%q) = %q, want %q", in, got, want)
		}
		if MaskAddresses(got) != got {
			t.Errorf("masking %q twice changed it", in)
		}
	}
}

func TestShowAddressesDropsPassword(t *testing.T) {
	got := ShowAddresses("postgresql://postgres:s3cret@db-prod-1.internal:5432/shop")
	if got != "postgresql://postgres@db-prod-1.internal:5432/shop" || strings.Contains(got, "s3cret") {
		t.Fatalf("ShowAddresses = %q", got)
	}
}
