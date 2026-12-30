package main

import (
	"slices"
	"testing"
	"time"
)

func TestLogTimeFormat(t *testing.T) {
	if got := time.Date(2_026, 12, 8, 22, 9, 11, 0, time.UTC).Format(logTimeFormat); got != "2026-12-08 22:09:11" {
		t.Errorf("log timestamp = %q, want MercuryCore's 2026-12-08 22:09:11", got)
	}
}

func TestStdLogWriterForwardsWholeLines(t *testing.T) {
	var lines []string

	w := &stdLogWriter{
		emit: func(s string) {
			lines = append(lines, s)
		},
	}

	if _, err := w.Write([]byte("first line\npart")); err != nil {
		t.Fatal(err)
	}

	if _, err := w.Write([]byte("ial\n\nsecond\n")); err != nil {
		t.Fatal(err)
	}

	if want := []string{"first line", "partial", "second"}; !slices.Equal(lines, want) {
		t.Errorf("forwarded lines = %q, want %q", lines, want)
	}
}
