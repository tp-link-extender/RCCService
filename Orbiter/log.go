package main

import (
	"fmt"
	"os"
	"time"

	c "github.com/TwiN/go-color"
)

// Hey, Go date formatting isn't so bad
func Log(txt string) {
	fmt.Println(time.Now().Format("2006/01/02, 15:04:05 "), txt)
}

// so that I don't have to write this every time
func Fatal(err error, txt string) {
	if err == nil {
		return
	}

	fmt.Println(err)
	Log(c.InRed(txt))
	os.Exit(1)
}
