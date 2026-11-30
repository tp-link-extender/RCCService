package main

import (
	"io"
	"net/http"
	"testing"
)

func TestNewSOAPRequest(t *testing.T) {
	const (
		port   = 12345
		action = "http://roblox.com/OpenJobEx"
		body   = "<OpenJobEx/>"
	)

	req, err := newSOAPRequest(port, action, body)
	if err != nil {
		t.Fatal(err)
	}

	if req.Method != http.MethodPost {
		t.Errorf("method = %q, want %q", req.Method, http.MethodPost)
	}

	if got := req.URL.String(); got != "http://localhost:12345" {
		t.Errorf("URL = %q, want %q", got, "http://localhost:12345")
	}

	if got := req.Header.Get("Content-Type"); got != "text/xml; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", got, "text/xml; charset=utf-8")
	}

	if got := req.Header.Get("SOAPAction"); got != action {
		t.Errorf("SOAPAction = %q, want %q", got, action)
	}

	gotBody, err := io.ReadAll(req.Body)
	if err != nil {
		t.Fatal(err)
	}

	if string(gotBody) != body {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
}
