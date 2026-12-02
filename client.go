package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type DaemonClient struct {
	socketPath string
	http       *http.Client
	streamHTTP *http.Client
}

func newDaemonClient(socketPath string) *DaemonClient {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	return &DaemonClient{
		socketPath: socketPath,
		http: &http.Client{
			Transport: &http.Transport{DialContext: dial},
			Timeout:   30 * time.Second,
		},
		streamHTTP: &http.Client{
			Transport: &http.Transport{DialContext: dial},
		},
	}
}

func (c *DaemonClient) doJSON(method, path string, reqBody any, out any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://intern"+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("intern daemon at %s is not running: %w", c.socketPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != "" {
			return fmt.Errorf("%s", apiErr.Error)
		}
		return fmt.Errorf("daemon returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *DaemonClient) Status() (DaemonStatus, error) {
	var st DaemonStatus
	err := c.doJSON(http.MethodGet, "/status", nil, &st)
	return st, err
}

func (c *DaemonClient) Channels() ([]IrvcChannel, error) {
	var chs []IrvcChannel
	err := c.doJSON(http.MethodGet, "/channels", nil, &chs)
	return chs, err
}

func (c *DaemonClient) History(channelID int64, limit int, before int64) ([]IrvcMessage, bool, error) {
	q := url.Values{}
	q.Set("channel", fmt.Sprintf("%d", channelID))
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if before > 0 {
		q.Set("before", fmt.Sprintf("%d", before))
	}
	var resp struct {
		Messages []IrvcMessage `json:"messages"`
		HasMore  bool          `json:"hasMore"`
	}
	err := c.doJSON(http.MethodGet, "/history?"+q.Encode(), nil, &resp)
	return resp.Messages, resp.HasMore, err
}

func (c *DaemonClient) Reply(channelID int64, body string) (IrvcMessage, error) {
	var msg IrvcMessage
	err := c.doJSON(http.MethodPost, "/reply", map[string]any{
		"channelId": channelID,
		"body":      body,
	}, &msg)
	return msg, err
}

func (c *DaemonClient) React(messageID int64, reaction string) (IrvcMessage, error) {
	var msg IrvcMessage
	err := c.doJSON(http.MethodPost, "/react", map[string]any{
		"messageId": messageID,
		"reaction":  reaction,
	}, &msg)
	return msg, err
}

func (c *DaemonClient) Upload(channelID int64, path, caption string) (string, IrvcMessage, error) {
	var resp struct {
		URL     string      `json:"url"`
		Message IrvcMessage `json:"message"`
	}
	err := c.doJSON(http.MethodPost, "/upload", map[string]any{
		"channelId": channelID,
		"path":      path,
		"caption":   caption,
	}, &resp)
	return resp.URL, resp.Message, err
}

func (c *DaemonClient) MarkRead(channelID int64) error {
	return c.doJSON(http.MethodPost, "/read", map[string]any{"channelId": channelID}, nil)
}

func (c *DaemonClient) Typing(channelID int64) error {
	return c.doJSON(http.MethodPost, "/typing", map[string]any{"channelId": channelID}, nil)
}

func (c *DaemonClient) Watch(once bool, channel string, out io.Writer) error {
	q := url.Values{}
	if once {
		q.Set("once", "1")
	}
	if channel != "" {
		q.Set("channel", channel)
	}
	path := "/watch"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	resp, err := c.streamHTTP.Get("http://intern" + path)
	if err != nil {
		return fmt.Errorf("intern daemon at %s is not running: %w", c.socketPath, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("watch failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if _, err := fmt.Fprintln(out, sc.Text()); err != nil {
			return err
		}
		if f, ok := out.(interface{ Sync() error }); ok {
			_ = f.Sync()
		}
		if once {
			return nil
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if once {
		return fmt.Errorf("intern daemon disconnected before delivering an event")
	}
	return fmt.Errorf("intern daemon disconnected")
}
