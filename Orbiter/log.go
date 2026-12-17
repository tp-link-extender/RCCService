package main

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"time"

	c "github.com/TwiN/go-color"
)

// stdLogWriter forwards whole lines written to the standard library logger through Log, buffering partial writes until a line is complete
type stdLogWriter struct {
	buf []byte
	emit func(string)
}

// logTimeFormat is the timestamp layout every Orbiter log line uses, matching the MercuryCore services: 2026-12-08 22:09:11
const logTimeFormat = "2006-01-02 15:04:05"

func init() {
	// the standard library logger's own flags can only stamp dates with slashes, so its lines are restamped by Log instead
	log.SetFlags(0)
	log.SetOutput(newStdLogWriter())
}

// Hey, Go date formatting isn't so bad
func Log(txt string) {
	fmt.Println(time.Now().Format(logTimeFormat), txt)
}

// fatalCleanup runs before Fatal exits, so spawned RCC instances don't outlive the Orbiter
var fatalCleanup func()

// setFatalCleanup registers the cleanup Fatal runs before exiting
func setFatalCleanup(cleanup func()) {
	fatalCleanup = cleanup
}

// so that I don't have to write this every time
func Fatal(err error, txt string) {
	if err == nil {
		return
	}

	fmt.Println(err)
	Log(c.InRed(txt))

	if fatalCleanup != nil {
		fatalCleanup()
	}

	os.Exit(1)
}

func newStdLogWriter() *stdLogWriter {
	return &stdLogWriter{
		emit: Log,
	}
}

func (w *stdLogWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)

	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}

		if line := string(w.buf[:i]); line != "" {
			w.emit(line)
		}

		w.buf = w.buf[i+1:]
	}

	return len(p), nil
}
