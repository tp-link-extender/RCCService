package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type testReadCloser struct {
	io.Reader

	closed bool
}

func TestNewSOAPRequest(t *testing.T) {
	const (
		port = 12345
		action = "http://roblox.com/OpenJobEx"
		body = "<OpenJobEx/>"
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

func TestReadAndCloseBody(t *testing.T) {
	body := &testReadCloser{
		Reader: strings.NewReader("response body"),
	}

	got, err := readAndCloseBody(body)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "response body" {
		t.Errorf("body = %q, want %q", got, "response body")
	}

	if !body.closed {
		t.Error("body was not closed")
	}
}

func (r *testReadCloser) Close() error {
	r.closed = true

	return nil
}
