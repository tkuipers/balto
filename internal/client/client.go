// Package client makes Balto's JSON calls.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"

	"balto/internal/server"
)

type Client struct {
	Base  string
	Token string
	HTTP  *http.Client
}

// Socket makes a client that talks to the operator's socket.
func Socket(path string) *Client {
	return &Client{Base: "http://balto", HTTP: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}}}}
}

// Stream writes the body of the answer to w. An answer that breaks off is an error.
func (c *Client) Stream(ctx context.Context, path string, in any, w io.Writer) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.Base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		var e server.ErrorReply
		if json.NewDecoder(res.Body).Decode(&e) == nil && e.Error != nil {
			return e.Error
		}
		return fmt.Errorf("the server answered %s", res.Status)
	}
	_, err = io.Copy(w, res.Body)
	return err
}

// Call returns a *server.Error when the server refused. Any other error means
// that the call may not have arrived, and can be made again.
func (c *Client) Call(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.Base+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		return json.NewDecoder(res.Body).Decode(out)
	}
	var e server.ErrorReply
	if err := json.NewDecoder(res.Body).Decode(&e); err != nil || e.Error == nil || res.StatusCode >= 500 {
		return fmt.Errorf("the server answered %s", res.Status)
	}
	return e.Error
}
