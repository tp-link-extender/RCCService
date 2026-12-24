package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	c "github.com/TwiN/go-color"
)

// newSOAPRequest builds a SOAP POST with the headers RCCService expects
func newSOAPRequest(port int, action, body string) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://localhost:%d", port), strings.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", action)

	return req, nil
}

// readAndCloseBody reads an HTTP response body, refusing one over limit bytes, and closes it
func readAndCloseBody(body io.ReadCloser, limit int64) ([]byte, error) {
	defer body.Close()

	b, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}

	if int64(len(b)) > limit {
		return nil, fmt.Errorf("response is over %d bytes", limit)
	}

	return b, nil
}

// postSOAP sends a SOAP body to an instance and returns its response. On a fault the response is still returned, alongside an error wrapping errSOAPFault.
func (p *pool) postSOAP(port int, action, body string) ([]byte, error) {
	req, err := newSOAPRequest(port, action, body)
	if err != nil {
		return nil, err
	}

	res, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send request to RCCService: %w", err)
	}

	response, err := readAndCloseBody(res.Body, maxSOAPResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("read RCCService response: %w", err)
	}

	if strings.Contains(string(response), "SOAP-ENV:Fault") {
		return response, fmt.Errorf("%w: %s", errSOAPFault, response)
	}

	return response, nil
}

// closeJobOn sends a CloseJob request to an instance, logging a refusal or failure. This RCC build only implements CloseJob (CloseJobEx doesn't exist on it)
func (p *pool) closeJobOn(instance *rccInstance, id string) {
	const method = "CloseJob"

	body := strings.ReplaceAll(closeTemplate, "_TASK_ID", xmlText.Replace(id))

	if response, err := p.postSOAP(instance.port, "http://roblox.com/"+method, body); errors.Is(err, errSOAPFault) {
		Log(c.InRed(fmt.Sprintf("RCCService rejected close of job %s: %s", id, string(response))))
	} else if err != nil {
		Log(c.InRed(fmt.Sprintf("Failed to close job %s: %s", id, err.Error())))
	}
}
