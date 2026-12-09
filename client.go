package main

import (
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
	sessionID  string
	http       *http.Client
}

func newDaemonClient(socketPath, sessionID string) *DaemonClient {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	return &DaemonClient{
		socketPath: socketPath,
		sessionID:  sessionID,
		http: &http.Client{
			Transport: &http.Transport{DialContext: dial},
			Timeout:   30 * time.Second,
		},
	}
}

func (c *DaemonClient) withSession(sessionID string) *DaemonClient {
	if c == nil || sessionID == "" {
		return c
	}
	cp := *c
	cp.sessionID = sessionID
	return &cp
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
	if c.sessionID != "" {
		req.Header.Set("X-Intern-Session-ID", c.sessionID)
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

func (c *DaemonClient) History(channelID int64, limit int, before int64, since int64) ([]IrvcMessage, bool, error) {
	q := url.Values{}
	if channelID > 0 {
		q.Set("channel", fmt.Sprintf("%d", channelID))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if before > 0 {
		q.Set("before", fmt.Sprintf("%d", before))
	}
	if since > 0 {
		q.Set("since", fmt.Sprintf("%d", since))
	}
	var resp struct {
		Messages []IrvcMessage `json:"messages"`
		HasMore  bool          `json:"hasMore"`
	}
	err := c.doJSON(http.MethodGet, "/history?"+q.Encode(), nil, &resp)
	return resp.Messages, resp.HasMore, err
}

func (c *DaemonClient) Catchup(channelID int64, sinceID int64, hasSince bool, limit int, peek bool) (CatchupResult, error) {
	q := url.Values{}
	if channelID > 0 {
		q.Set("channel", fmt.Sprintf("%d", channelID))
	}
	if hasSince {
		q.Set("since", fmt.Sprintf("%d", sinceID))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if peek {
		q.Set("peek", "1")
	}
	var res CatchupResult
	err := c.doJSON(http.MethodGet, "/catchup?"+q.Encode(), nil, &res)
	return res, err
}

func (c *DaemonClient) Thread(messageID int64) (IrvcMessage, []IrvcMessage, error) {
	q := url.Values{}
	if messageID > 0 {
		q.Set("message", fmt.Sprintf("%d", messageID))
	}
	var resp struct {
		Root    IrvcMessage   `json:"root"`
		Replies []IrvcMessage `json:"replies"`
	}
	err := c.doJSON(http.MethodGet, "/thread?"+q.Encode(), nil, &resp)
	return resp.Root, resp.Replies, err
}

func (c *DaemonClient) Reply(channelID int64, body, mode string) (IrvcMessage, error) {
	payload := map[string]any{
		"body": body,
	}
	if channelID > 0 {
		payload["channelId"] = channelID
	}
	if mode != "" {
		payload["mode"] = mode
	}
	var msg IrvcMessage
	err := c.doJSON(http.MethodPost, "/reply", payload, &msg)
	return msg, err
}

func (c *DaemonClient) React(messageID int64, reaction string) (IrvcMessage, error) {
	payload := map[string]any{
		"reaction": reaction,
	}
	if messageID > 0 {
		payload["messageId"] = messageID
	}
	var msg IrvcMessage
	err := c.doJSON(http.MethodPost, "/react", payload, &msg)
	return msg, err
}

func (c *DaemonClient) Upload(channelID int64, path, caption, mode string) (string, IrvcMessage, error) {
	payload := map[string]any{
		"path":    path,
		"caption": caption,
	}
	if channelID > 0 {
		payload["channelId"] = channelID
	}
	if mode != "" {
		payload["mode"] = mode
	}
	var resp struct {
		URL     string      `json:"url"`
		Message IrvcMessage `json:"message"`
	}
	err := c.doJSON(http.MethodPost, "/upload", payload, &resp)
	return resp.URL, resp.Message, err
}

func (c *DaemonClient) MarkRead(channelID int64) error {
	payload := map[string]any{}
	if channelID > 0 {
		payload["channelId"] = channelID
	}
	return c.doJSON(http.MethodPost, "/read", payload, nil)
}

func (c *DaemonClient) Typing(channelID int64) error {
	payload := map[string]any{}
	if channelID > 0 {
		payload["channelId"] = channelID
	}
	return c.doJSON(http.MethodPost, "/typing", payload, nil)
}
