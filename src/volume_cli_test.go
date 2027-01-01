package main

import (
	"io"
	"strings"
	"testing"
)

func TestVolumeUsage(t *testing.T) {
	err := run(t.Context(), []string{"volume"}, env(nil), nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "usage: arx volume") {
		t.Fatalf("missing volume usage: %v", err)
	}
}
