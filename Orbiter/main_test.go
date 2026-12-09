package main

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

func TestCertLoggerTimestampsLikeLog(t *testing.T) {
	var buf bytes.Buffer

	certLogger(&buf).Info("started background certificate maintenance")

	out := buf.String()

	// certmagic's default logger stamps lines with epoch seconds in floating point; ours uses Log's date format like every other Orbiter line
	if !regexp.MustCompile(`^\d{4}/\d{2}/\d{2}, \d{2}:\d{2}:\d{2}\tinfo\t`).MatchString(out) {
		t.Errorf("certmagic log line = %q, want a Log-style timestamp", out)
	}

	if !strings.Contains(out, "started background certificate maintenance") {
		t.Errorf("certmagic log line lost its message: %q", out)
	}
}
