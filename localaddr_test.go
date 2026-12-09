package main

import "testing"

func TestLocalAddr(t *testing.T) {
	for in, want := range map[string]string{
		":8787":             "127.0.0.1:8787",
		"0.0.0.0:8787":      "127.0.0.1:8787",
		"[::]:8787":         "127.0.0.1:8787",
		"192.168.1.20:8787": "192.168.1.20:8787",
		"[::1]:8787":        "[::1]:8787",
		"localhost:9000":    "localhost:9000",
	} {
		if got := localAddr(in); got != want {
			t.Errorf("localAddr(%q) = %q, want %q", in, got, want)
		}
	}
}
