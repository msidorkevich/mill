package config

import (
	"errors"
	"testing"
)

func TestUnknownKeysErrorWrapsSentinelAndKeepsText(t *testing.T) {
	_, err := Parse("zzz_a = 1\nzzz_b = 2\n")
	if err == nil {
		t.Fatal("Parse accepted unknown keys")
	}
	if !errors.Is(err, ErrUnknownKeys) {
		t.Fatalf("error %v does not wrap ErrUnknownKeys", err)
	}
	if want := "unknown config keys: zzz_a, zzz_b"; err.Error() != want {
		t.Fatalf("error text = %q, want %q", err.Error(), want)
	}
}
