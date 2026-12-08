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
	source     string
	http       *http.Client
	traceHTTP  *http.Client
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
		traceHTTP: &http.Client{
			Transport: &http.Transport{DialContext: dial},
			Timeout:   1500 * time.Millisecond,
		},
		streamHTTP: &http.Client{
			Transport: &http.Transport{DialContext: dial},
		},
	}
}

func (c *DaemonClient) withSource(src string) *DaemonClient {
	if c == nil {
		return nil
	}
	cp := *c
	cp.source = src
	return &cp
}

func (c *DaemonClient) doJSONContext(ctx context.Context, client *http.Client, method, path string, reqBody any, out any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://intern"+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.source != "" {
		req.Header.Set("X-Intern-Source", c.source)
	}
	resp, err := client.Do(req)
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

func (c *DaemonClient) doJSONWith(client *http.Client, method, path string, reqBody any, out any) error {
	return c.doJSONContext(context.Background(), client, method, path, reqBody, out)
}

func (c *DaemonClient) doJSON(method, path string, reqBody any, out any) error {
	return c.doJSONWith(c.http, method, path, reqBody, out)
}

func (c *DaemonClient) Status() (DaemonStatus, error) {
	var st DaemonStatus
	err := c.doJSON(http.MethodGet, "/status", nil, &st)
	return st, err
}

func (c *DaemonClient) Active() (ActiveContext, error) {
	var ctx ActiveContext
	err := c.doJSON(http.MethodGet, "/active", nil, &ctx)
	return ctx, err
}

func (c *DaemonClient) Channels() ([]IrvcChannel, error) {
	var chs []IrvcChannel
	err := c.doJSON(http.MethodGet, "/channels", nil, &chs)
	return chs, err
}

func (c *DaemonClient) History(channelID int64, limit int, before int64, since int64) ([]IrvcMessage, bool, error) {
	q := url.Values{}
	q.Set("channel", fmt.Sprintf("%d", channelID))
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
	q.Set("channel", fmt.Sprintf("%d", channelID))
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
	var resp struct {
		Root    IrvcMessage   `json:"root"`
		Replies []IrvcMessage `json:"replies"`
	}
	err := c.doJSON(http.MethodGet, fmt.Sprintf("/thread?message=%d", messageID), nil, &resp)
	return resp.Root, resp.Replies, err
}

func (c *DaemonClient) Reply(channelID int64, body string, replyToID, threadRootID int64) (IrvcMessage, error) {
	payload := map[string]any{
		"channelId": channelID,
		"body":      body,
	}
	if replyToID > 0 {
		payload["replyToId"] = replyToID
	}
	if threadRootID > 0 {
		payload["threadRootId"] = threadRootID
	}
	var msg IrvcMessage
	err := c.doJSON(http.MethodPost, "/reply", payload, &msg)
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

func (c *DaemonClient) Upload(channelID int64, path, caption string, replyToID, threadRootID int64) (string, IrvcMessage, error) {
	payload := map[string]any{
		"channelId": channelID,
		"path":      path,
		"caption":   caption,
	}
	if replyToID > 0 {
		payload["replyToId"] = replyToID
	}
	if threadRootID > 0 {
		payload["threadRootId"] = threadRootID
	}
	var resp struct {
		URL     string      `json:"url"`
		Message IrvcMessage `json:"message"`
	}
	err := c.doJSON(http.MethodPost, "/upload", payload, &resp)
	return resp.URL, resp.Message, err
}

func (c *DaemonClient) Approve(req ApprovalRequest) (ApprovalResult, error) {
	return c.ApproveContext(context.Background(), req)
}

func (c *DaemonClient) ApproveContext(ctx context.Context, req ApprovalRequest) (ApprovalResult, error) {
	var res ApprovalResult
	err := c.doJSONContext(ctx, c.streamHTTP, http.MethodPost, "/approve", req, &res)
	return res, err
}

func (c *DaemonClient) Ack(seqs []int64) error {
	if len(seqs) == 0 {
		return nil
	}
	return c.doJSON(http.MethodPost, "/ack", map[string]any{"seqs": seqs}, nil)
}

func (c *DaemonClient) MarkRead(channelID int64) error {
	return c.doJSON(http.MethodPost, "/read", map[string]any{"channelId": channelID}, nil)
}

func (c *DaemonClient) Typing(channelID int64) error {
	return c.doJSON(http.MethodPost, "/typing", map[string]any{"channelId": channelID}, nil)
}

func (c *DaemonClient) RecordTrace(entry TraceEntry) error {
	if c == nil {
		return nil
	}
	return c.doJSONWith(c.traceHTTP, http.MethodPost, "/traces", entry, nil)
}

func (c *DaemonClient) Traces(since int64, limit int) ([]QueueEvent, []TraceEntry, error) {
	q := url.Values{}
	if since > 0 {
		q.Set("since", fmt.Sprintf("%d", since))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	path := "/traces"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var resp struct {
		Events []QueueEvent `json:"events"`
		Traces []TraceEntry `json:"traces"`
	}
	err := c.doJSON(http.MethodGet, path, nil, &resp)
	return resp.Events, resp.Traces, err
}

func (c *DaemonClient) StreamTraces(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://intern/traces/stream", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.streamHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		resp.Body.Close()
		return nil, fmt.Errorf("daemon trace stream returned %d", resp.StatusCode)
	}
	return resp, nil
}

func (c *DaemonClient) Watch(once bool, channel string, noContext bool, out io.Writer) error {
	return c.WatchContext(context.Background(), once, channel, noContext, out)
}

func (c *DaemonClient) WatchContext(ctx context.Context, once bool, channel string, noContext bool, out io.Writer) error {
	return c.WatchContextOpts(ctx, once, channel, noContext, false, out)
}

func (c *DaemonClient) WatchContextOpts(ctx context.Context, once bool, channel string, noContext bool, noAck bool, out io.Writer) error {
	q := url.Values{}
	if once {
		q.Set("once", "1")
	}
	if channel != "" {
		q.Set("channel", channel)
	}
	if noContext {
		q.Set("context", "0")
	}
	if noAck {
		q.Set("ack", "0")
	}
	path := "/watch"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://intern"+path, nil)
	if err != nil {
		return err
	}
	resp, err := c.streamHTTP.Do(req)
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
	gotLine := false
	for sc.Scan() {
		gotLine = true
		if _, err := fmt.Fprintln(out, sc.Text()); err != nil {
			return err
		}
		if f, ok := out.(interface{ Sync() error }); ok {
			_ = f.Sync()
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if once {
		if !gotLine {
			return fmt.Errorf("intern daemon disconnected before delivering an event")
		}
		return nil
	}
	return fmt.Errorf("intern daemon disconnected")
}
