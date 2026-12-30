package main

import (
	"context"
	"encoding/xml"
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
	return p.postSOAPContext(context.Background(), port, action, body)
}

func (p *pool) postSOAPContext(ctx context.Context, port int, action, body string) ([]byte, error) {
	req, err := newSOAPRequest(port, action, body)
	if err != nil {
		return nil, err
	}

	res, err := p.client.Do(req.WithContext(ctx))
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

	if res.StatusCode != http.StatusOK {
		return response, fmt.Errorf("RCCService returned HTTP %d", res.StatusCode)
	}

	return response, nil
}

// Releasing a pool slot does not prove that the engine stopped the job. Keep failed closes until a retry succeeds or the process exits.
func (p *pool) closeJobOn(ctx context.Context, instance *rccInstance, id string) error {
	const method = "CloseJob"

	body := strings.ReplaceAll(closeTemplate, "_TASK_ID", xmlText.Replace(id))

	response, err := p.postSOAPContext(ctx, instance.port, "http://roblox.com/"+method, body)
	if err == nil {
		var reply struct {
			XMLName xml.Name `xml:"Envelope"`
			Closed *struct{} `xml:"Body>CloseJobResponse"`
		}
		if xml.Unmarshal(response, &reply) != nil || reply.Closed == nil {
			err = fmt.Errorf("missing RCC CloseJob acknowledgement for job %s", id)
		}
	}

	if err != nil {
		Log(c.InRed(fmt.Sprintf("Failed to close job %s: %s", id, err.Error())))
	}

	if instance.kind == "host" {
		p.mu.Lock()
		if err != nil && !instance.exited {
			if p.unconfirmed == nil {
				p.unconfirmed = make(map[string]*rccInstance)
			}
			p.unconfirmed[id] = instance
		} else if p.unconfirmed[id] == instance {
			delete(p.unconfirmed, id)
		}
		p.mu.Unlock()
	}

	return err
}
