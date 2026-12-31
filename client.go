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

const (
	turnHeader   = "X-Intern-Turn"
	roleHeader   = "X-Intern-Role"
	spaceHeader  = "X-Intern-Space"
	workerHeader = "X-Intern-Worker"
)

type DaemonClient struct {
	socketPath string
	token      string
	turn       string
	role       MCPRole
	spaceID    string
	workerID   string
	http       *http.Client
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
	}
}

func (c *DaemonClient) withToken(token string) *DaemonClient {
	cp := *c
	cp.token = token
	return &cp
}

func (c *DaemonClient) withTurn(turn string) *DaemonClient {
	cp := *c
	cp.turn = turn
	return &cp
}

func (c *DaemonClient) withScope(role MCPRole, spaceID, workerID string) *DaemonClient {
	cp := *c
	cp.role = role
	cp.spaceID = spaceID
	cp.workerID = workerID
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
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.turn != "" {
		req.Header.Set(turnHeader, c.turn)
	}
	if c.role != "" {
		req.Header.Set(roleHeader, string(c.role))
	}
	if c.spaceID != "" {
		req.Header.Set(spaceHeader, c.spaceID)
	}
	if c.workerID != "" {
		req.Header.Set(workerHeader, c.workerID)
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

func (c *DaemonClient) Reply(channelID int64, body, mode string, threadRootID, replyToID int64) (IrvcMessage, error) {
	payload := map[string]any{
		"body": body,
	}
	if channelID > 0 {
		payload["channelId"] = channelID
	}
	if mode != "" {
		payload["mode"] = mode
	}
	if threadRootID > 0 {
		payload["threadRootId"] = threadRootID
	}
	if replyToID > 0 {
		payload["replyToId"] = replyToID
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

func (c *DaemonClient) Upload(channelID int64, path, caption, mode string, threadRootID, replyToID int64) (string, IrvcMessage, error) {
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
	if threadRootID > 0 {
		payload["threadRootId"] = threadRootID
	}
	if replyToID > 0 {
		payload["replyToId"] = replyToID
	}
	var resp struct {
		URL     string      `json:"url"`
		Message IrvcMessage `json:"message"`
	}
	err := c.doJSON(http.MethodPost, "/upload", payload, &resp)
	return resp.URL, resp.Message, err
}

// --- Space & Worker API Client Methods ---

func (c *DaemonClient) SpaceContext(memoryOffset, memoryLimit int) (map[string]any, error) {
	q := url.Values{}
	if memoryOffset > 0 {
		q.Set("memory_offset", fmt.Sprintf("%d", memoryOffset))
	}
	if memoryLimit > 0 {
		q.Set("memory_limit", fmt.Sprintf("%d", memoryLimit))
	}
	var out map[string]any
	err := c.doJSON(http.MethodGet, "/space/context?"+q.Encode(), nil, &out)
	return out, err
}

func (c *DaemonClient) SpaceMemoryWrite(content, mode string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/space/memory", map[string]any{
		"content": content,
		"mode":    mode,
	}, &out)
	return out, err
}

func (c *DaemonClient) SpaceFileRead(relPath string, offset, limit int) (map[string]any, error) {
	q := url.Values{}
	q.Set("path", relPath)
	if offset > 0 {
		q.Set("offset", fmt.Sprintf("%d", offset))
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	var out map[string]any
	err := c.doJSON(http.MethodGet, "/space/file?"+q.Encode(), nil, &out)
	return out, err
}

func (c *DaemonClient) SpaceFileWrite(relPath, content string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/space/file", map[string]any{
		"path":    relPath,
		"content": content,
	}, &out)
	return out, err
}

func (c *DaemonClient) WorkerStart(title, prompt, project string, files []string) (map[string]any, error) {
	payload := map[string]any{
		"title":  title,
		"prompt": prompt,
	}
	if project != "" {
		payload["project"] = project
	}
	if len(files) > 0 {
		payload["files"] = files
	}
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/start", payload, &out)
	return out, err
}

func (c *DaemonClient) WorkerSend(workerID, message string, files []string) (map[string]any, error) {
	payload := map[string]any{
		"worker":  workerID,
		"message": message,
	}
	if len(files) > 0 {
		payload["files"] = files
	}
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/send", payload, &out)
	return out, err
}

func (c *DaemonClient) WorkerRead(workerID string, limit, offset int) (map[string]any, error) {
	q := url.Values{}
	q.Set("worker", workerID)
	if limit > 0 {
		q.Set("limit", fmt.Sprintf("%d", limit))
	}
	if offset > 0 {
		q.Set("offset", fmt.Sprintf("%d", offset))
	}
	var out map[string]any
	err := c.doJSON(http.MethodGet, "/worker/read?"+q.Encode(), nil, &out)
	return out, err
}

func (c *DaemonClient) WorkerList(includeArchived bool) (map[string]any, error) {
	q := url.Values{}
	if includeArchived {
		q.Set("include_archived", "1")
	}
	var out map[string]any
	err := c.doJSON(http.MethodGet, "/worker/list?"+q.Encode(), nil, &out)
	return out, err
}

func (c *DaemonClient) WorkerSearch(query, file string) (map[string]any, error) {
	q := url.Values{}
	if query != "" {
		q.Set("query", query)
	}
	if file != "" {
		q.Set("file", file)
	}
	var out map[string]any
	err := c.doJSON(http.MethodGet, "/worker/search?"+q.Encode(), nil, &out)
	return out, err
}

func (c *DaemonClient) WorkerAnswer(workerID, questionID, answer string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/answer", map[string]any{
		"worker":      workerID,
		"question_id": questionID,
		"answer":      answer,
	}, &out)
	return out, err
}

func (c *DaemonClient) WorkerStop(workerID string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/stop", map[string]any{
		"worker": workerID,
	}, &out)
	return out, err
}

func (c *DaemonClient) WorkerArchive(workerID string) (map[string]any, error) {
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/archive", map[string]any{
		"worker": workerID,
	}, &out)
	return out, err
}

func (c *DaemonClient) WorkerAsk(question string, choices []string) (map[string]any, error) {
	payload := map[string]any{
		"question": question,
	}
	if len(choices) > 0 {
		payload["choices"] = choices
	}
	var out map[string]any
	err := c.doJSON(http.MethodPost, "/worker/ask", payload, &out)
	return out, err
}

func (c *DaemonClient) SkillList() ([]SkillSummary, error) {
	var out []SkillSummary
	err := c.doJSON(http.MethodGet, "/skills", nil, &out)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []SkillSummary{}
	}
	return out, nil
}

func (c *DaemonClient) SkillLoad(name, file string) (string, error) {
	q := url.Values{}
	q.Set("name", name)
	if file != "" {
		q.Set("file", file)
	}
	var resp struct {
		Name    string `json:"name"`
		File    string `json:"file"`
		Content string `json:"content"`
	}
	err := c.doJSON(http.MethodGet, "/skills/load?"+q.Encode(), nil, &resp)
	return resp.Content, err
}
