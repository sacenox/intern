package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type IrvcUser struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
	Trusted  bool   `json:"trusted"`
}

type IrvcChannel struct {
	ID       int64   `json:"id"`
	Type     string  `json:"type"`
	Name     string  `json:"name"`
	Position int     `json:"position"`
	Unread   int     `json:"unread"`
	Members  []int64 `json:"members,omitempty"`
}

type IrvcReplyRef struct {
	ID       int64  `json:"id"`
	Username string `json:"username,omitempty"`
	Body     string `json:"body,omitempty"`
	Deleted  bool   `json:"deleted,omitempty"`
}

type IrvcMessage struct {
	ID           int64               `json:"id"`
	ChannelID    int64               `json:"channelId"`
	UserID       int64               `json:"userId"`
	Username     string              `json:"username"`
	Body         string              `json:"body"`
	CreatedAt    int64               `json:"createdAt"`
	EditedAt     int64               `json:"editedAt,omitempty"`
	ReplyToID    int64               `json:"replyToId,omitempty"`
	ReplyTo      *IrvcReplyRef       `json:"replyTo,omitempty"`
	ThreadRootID int64               `json:"threadRootId,omitempty"`
	ThreadCount  int                 `json:"threadCount,omitempty"`
	ThreadLastAt int64               `json:"threadLastAt,omitempty"`
	ThreadUsers  []string            `json:"threadUsers,omitempty"`
	Reactions    map[string][]string `json:"reactions,omitempty"`
}

type IrvcMention struct {
	Message IrvcMessage `json:"message"`
	Channel IrvcChannel `json:"channel"`
	Kind    string      `json:"kind"`
	Unread  bool        `json:"unread"`
}

type IrvcWSEvent struct {
	Type      string       `json:"type"`
	Message   *IrvcMessage `json:"message,omitempty"`
	Channel   *IrvcChannel `json:"channel,omitempty"`
	ChannelID int64        `json:"channelId,omitempty"`
	Username  string       `json:"username,omitempty"`
}

type IrvcClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newIrvcClient(baseURL, token string) *IrvcClient {
	return &IrvcClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *IrvcClient) doJSON(method, path string, reqBody any, out any) error {
	var body io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("irvc %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var apiErr struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != "" {
			return fmt.Errorf("irvc %s %s (%d): %s", method, path, resp.StatusCode, apiErr.Error)
		}
		return fmt.Errorf("irvc %s %s (%d): %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *IrvcClient) Me() (IrvcUser, error) {
	var u IrvcUser
	err := c.doJSON(http.MethodGet, "/api/me", nil, &u)
	return u, err
}

func (c *IrvcClient) Channels() ([]IrvcChannel, error) {
	var chs []IrvcChannel
	err := c.doJSON(http.MethodGet, "/api/channels", nil, &chs)
	return chs, err
}

func (c *IrvcClient) Messages(channelID int64, before int64) ([]IrvcMessage, bool, error) {
	path := fmt.Sprintf("/api/channels/%d/messages", channelID)
	if before > 0 {
		path += "?before=" + strconv.FormatInt(before, 10)
	}
	var resp struct {
		Messages []IrvcMessage `json:"messages"`
		HasMore  bool          `json:"hasMore"`
	}
	err := c.doJSON(http.MethodGet, path, nil, &resp)
	return resp.Messages, resp.HasMore, err
}

func (c *IrvcClient) Mentions() ([]IrvcMention, error) {
	var resp struct {
		Mentions []IrvcMention `json:"mentions"`
	}
	err := c.doJSON(http.MethodGet, "/api/mentions", nil, &resp)
	return resp.Mentions, err
}

func (c *IrvcClient) SendMessage(channelID int64, body string, replyToID, threadRootID int64) (IrvcMessage, error) {
	payload := map[string]any{"body": body}
	if replyToID > 0 {
		payload["replyToId"] = replyToID
	}
	if threadRootID > 0 {
		payload["threadRootId"] = threadRootID
	}
	var msg IrvcMessage
	err := c.doJSON(
		http.MethodPost,
		fmt.Sprintf("/api/channels/%d/messages", channelID),
		payload,
		&msg,
	)
	return msg, err
}

func (c *IrvcClient) EditMessage(messageID int64, body string) (IrvcMessage, error) {
	var msg IrvcMessage
	err := c.doJSON(
		http.MethodPatch,
		fmt.Sprintf("/api/messages/%d", messageID),
		map[string]string{"body": body},
		&msg,
	)
	return msg, err
}

func (c *IrvcClient) Thread(messageID int64) (IrvcMessage, []IrvcMessage, error) {
	var resp struct {
		Root    IrvcMessage   `json:"root"`
		Replies []IrvcMessage `json:"replies"`
	}
	err := c.doJSON(http.MethodGet, fmt.Sprintf("/api/messages/%d/thread", messageID), nil, &resp)
	return resp.Root, resp.Replies, err
}

func (c *IrvcClient) ToggleReaction(messageID int64, reaction string) (IrvcMessage, error) {
	var msg IrvcMessage
	err := c.doJSON(
		http.MethodPost,
		fmt.Sprintf("/api/messages/%d/reactions", messageID),
		map[string]string{"reaction": reaction},
		&msg,
	)
	return msg, err
}

func (c *IrvcClient) MarkRead(channelID int64) error {
	return c.doJSON(http.MethodPost, fmt.Sprintf("/api/channels/%d/read", channelID), nil, nil)
}

func (c *IrvcClient) Upload(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filepath.Base(filePath))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequest(http.MethodPost, c.baseURL+"/api/upload", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("irvc upload: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("irvc upload (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.URL, nil
}

func (c *IrvcClient) DialWS() (*wsConn, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/api/ws"
	hdr := http.Header{"Authorization": []string{"Bearer " + c.token}}
	return dialWS(u.String(), hdr, 10*time.Second)
}
