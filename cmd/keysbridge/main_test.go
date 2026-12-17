package main

import (
	"io"
	"testing"
)

func TestParseFlags(t *testing.T) {
	c, err := parseFlags([]string{"--listen", "10.0.0.1:7000", "--peer", "10.0.0.2"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if c.serialDev != "/dev/serial0" || c.peer.String() != "10.0.0.2" || c.listen != "10.0.0.1:7000" {
		t.Fatalf("got %+v", c)
	}
	bad := [][]string{
		{"--peer", "10.0.0.2"},
		{"--listen", "10.0.0.1:7000"},
		{"--listen", "0.0.0.0:7000", "--peer", "10.0.0.2"},
		{"--listen", ":7000", "--peer", "10.0.0.2"},
		{"--listen", "10.0.0.1:7000", "--peer", "0.0.0.0"},
		{"--listen", "10.0.0.1:7000", "--peer", "10.0.0.2", "--serial-dev", ""},
		{"--listen", "10.0.0.1:7000", "--peer", "10.0.0.2", "extra"},
	}
	for _, args := range bad {
		if _, err := parseFlags(args, io.Discard); err == nil {
			t.Errorf("parseFlags(%q) accepted", args)
		}
	}
}
