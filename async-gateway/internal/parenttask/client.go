package parenttask

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/security"
)

const (
	OwnerPrefix             = "parent:"
	KeyExpiredCode          = "managed_key_expired"
	GrantAuthorization      = "Bearer parentgrant"
	controlTimeout          = 5 * time.Second
	maxControlResponseBytes = 4096
)

var (
	ErrUnavailable = errors.New("task identity service unavailable")
	ErrDenied      = errors.New("task authorization denied")
	ErrKeyExpired  = errors.New("API Key 已到期，请联系发放方续期。如需核验余额，请向平台提供购买或接收记录")
)

type Client struct {
	baseURL     string
	secret      string
	ownerSecret string
	client      *http.Client
}

type operation struct {
	Result        string `json:"result,omitempty"`
	FailureReason string `json:"failure_reason,omitempty"`
	Action        string `json:"action"`
	TaskID        string `json:"task_id,omitempty"`
	Model         string `json:"model,omitempty"`
	Path          string `json:"path,omitempty"`
	Query         string `json:"query,omitempty"`
	BodyHash      string `json:"body_hash,omitempty"`
	ExpiresAt     int64  `json:"expires_at,omitempty"`
}

type identity struct {
	Kind    string `json:"kind"`
	TokenID int    `json:"token_id"`
	Version int    `json:"version"`
	State   string `json:"state"`
}

func New(cfg config.Config) *Client {
	if !cfg.ManagedTasksEnabled {
		return nil
	}
	return &Client{
		baseURL:     strings.TrimRight(cfg.NewAPIBaseURL, "/"),
		secret:      cfg.NewAPITaskSecret,
		ownerSecret: cfg.OwnerHashSecret,
		client:      &http.Client{Timeout: controlTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
}

func IsManaged(t *domain.Task) bool { return strings.HasPrefix(t.OwnerHash, OwnerPrefix) }

func (c *Client) sign(req *http.Request, taskID string, body []byte) error {
	if c == nil || len(c.secret) < 32 {
		return ErrUnavailable
	}
	at := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(c.secret))
	fmt.Fprintf(mac, "v1\n%s\n%s\n%s\n%s\n%x\n%x", at, req.Method, req.URL.RequestURI(), taskID,
		sha256.Sum256([]byte(req.Header.Get("Authorization"))), sha256.Sum256(body))
	req.Header.Set("X-Banana-Auth-Time", at)
	req.Header.Set("X-Banana-Task-ID", taskID)
	req.Header.Set("X-Banana-Signature", hex.EncodeToString(mac.Sum(nil)))
	return nil
}

func (op operation) unavailable(stage string, status int, reason string) error {
	// 原始网络错误可能带有 URL，控制响应可能含有用户数据。
	log.Printf("event=managed_task_control_unavailable action=%s stage=%s status=%d reason=%s task_id=%s", op.Action, stage, status, reason, op.TaskID)
	return ErrUnavailable
}

func controlIOReason(err error) string {
	var networkErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.As(err, &networkErr) && networkErr.Timeout():
		return "timeout"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "truncated_body"
	default:
		return "io_error"
	}
}

func (c *Client) call(ctx context.Context, auth string, input operation) (identity, error) {
	if c == nil {
		return identity{}, input.unavailable("request", 0, "disabled")
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return identity{}, input.unavailable("request", 0, "encode")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/internal/parent-task", bytes.NewReader(raw))
	if err != nil {
		return identity{}, input.unavailable("request", 0, "build")
	}
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if err := c.sign(req, input.TaskID, raw); err != nil {
		return identity{}, input.unavailable("request", 0, "sign")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return identity{}, input.unavailable("send", 0, controlIOReason(err))
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	if status != http.StatusOK && status != http.StatusForbidden {
		return identity{}, input.unavailable("response", status, "http_status")
	}
	raw, err = io.ReadAll(io.LimitReader(resp.Body, maxControlResponseBytes+1))
	if err != nil {
		return identity{}, input.unavailable("read", status, controlIOReason(err))
	}
	if len(raw) > maxControlResponseBytes {
		return identity{}, input.unavailable("read", status, "body_too_large")
	}
	return input.decodeResponse(status, raw)
}

func (op operation) decodeResponse(status int, raw []byte) (identity, error) {
	if status == http.StatusForbidden {
		// 边缘代理和混合版本返回的通用 403 不足以撤销已受理任务。
		var denial struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &denial) != nil {
			return identity{}, op.unavailable("decode", status, "invalid_json")
		}
		switch denial.Code {
		case "grant_denied":
			return identity{}, ErrDenied
		case KeyExpiredCode:
			if op.Action == "resolve" || op.Action == "register" {
				return identity{}, ErrKeyExpired
			}
		}
		return identity{}, op.unavailable("validate", status, "unknown_denial")
	}
	var result struct {
		Success bool     `json:"success"`
		Data    identity `json:"data"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return identity{}, op.unavailable("decode", status, "invalid_json")
	}
	if !result.Success {
		return identity{}, op.unavailable("validate", status, "unsuccessful")
	}
	switch result.Data.Kind {
	case "ordinary":
		if result.Data.TokenID == 0 && result.Data.Version == 0 && result.Data.State == "" {
			return result.Data, nil
		}
	case "managed":
		if result.Data.TokenID > 0 && result.Data.Version > 0 {
			return result.Data, nil
		}
	}
	return identity{}, op.unavailable("validate", status, "invalid_identity")
}

func (c *Client) owner(auth string, id identity) (string, error) {
	if id.Kind == "ordinary" {
		return security.DeriveOwnerHash(c.ownerSecret, auth)
	}
	mac := hmac.New(sha256.New, []byte(c.ownerSecret))
	fmt.Fprintf(mac, "managed-token:%d", id.TokenID)
	return OwnerPrefix + hex.EncodeToString(mac.Sum(nil)), nil
}

func (c *Client) Authorize(ctx context.Context, auth string) (string, error) {
	id, err := c.call(ctx, auth, operation{Action: "resolve"})
	if err != nil {
		return "", err
	}
	return c.owner(auth, id)
}

func (c *Client) Register(ctx context.Context, auth string, t *domain.Task, p *domain.TaskPayload) (string, error) {
	input := operation{Action: "register", TaskID: t.ID, Model: t.Model, Path: t.RequestPath, Query: t.RequestQuery,
		BodyHash: fmt.Sprintf("%x", sha256.Sum256(p.RequestBodyJSON)), ExpiresAt: p.ExpiresAt.Unix()}
	id, err := c.call(ctx, auth, input)
	if err != nil {
		return "", err
	}
	if id.Kind == "managed" && id.State != "registered" {
		return "", input.unavailable("validate", http.StatusOK, "unexpected_state")
	}
	return c.owner(auth, id)
}

func (c *Client) change(ctx context.Context, op operation) (string, error) {
	data, err := c.call(ctx, "", op)
	if err != nil {
		return "", err
	}
	if data.Kind != "managed" {
		return "", op.unavailable("validate", http.StatusOK, "unexpected_identity")
	}
	return data.State, nil
}

func (c *Client) Accept(ctx context.Context, id string) error {
	op := operation{Action: "accept", TaskID: id}
	state, err := c.change(ctx, op)
	// 确认响应丢失时只核对原任务，不能重新登记。
	if errors.Is(err, ErrUnavailable) {
		op.Action = "status"
		state, err = c.change(context.WithoutCancel(ctx), op)
	}
	if err != nil {
		return err
	}
	switch state {
	case "accepted":
		return nil
	case "cancelled":
		return ErrDenied
	default:
		return op.unavailable("validate", http.StatusOK, "unexpected_state")
	}
}

func (c *Client) Cancel(ctx context.Context, id string) error {
	op := operation{Action: "cancel", TaskID: id}
	state, err := c.change(context.WithoutCancel(ctx), op)
	if err != nil {
		return err
	}
	if state != "cancelled" {
		return op.unavailable("validate", http.StatusOK, "unexpected_state")
	}
	return nil
}

// JSONB 会重新排版请求并改变字段顺序。入队前已由校验器按同一规则序列化。
func CanonicalBody(body []byte) ([]byte, error) {
	var request map[string]any
	if err := json.Unmarshal(body, &request); err != nil || request == nil {
		return nil, ErrDenied
	}
	return json.Marshal(request)
}

func (c *Client) SignDispatch(req *http.Request, id string, body []byte) error {
	req.Header.Set("Authorization", GrantAuthorization)
	req.Header.Set("Content-Type", "application/json")
	return c.sign(req, id, body)
}

// 只回传任务状态和固定类别，原始错误、URL 和结果内容都留在网关。
func (c *Client) Report(ctx context.Context, taskID string, status domain.TaskStatus, code string) error {
	op := operation{Action: "result", TaskID: taskID, Result: string(status)}
	switch status {
	case domain.TaskStatusUncertain:
		op.FailureReason = "transport_unknown"
	case domain.TaskStatusFailed:
		switch code {
		case "invalid_request", "upstream_rate_limited", "insufficient_balance", "grant_denied", "auth_failed", "safety_blocked":
			op.FailureReason = code
		default:
			op.FailureReason = "upstream_error"
		}
	case domain.TaskStatusSucceeded:
	default:
		return ErrDenied
	}
	id, err := c.call(ctx, "", op)
	if errors.Is(err, ErrUnavailable) && ctx.Err() == nil {
		id, err = c.call(ctx, "", op)
	}
	if err != nil {
		return err
	}
	if id.Kind != "managed" || id.State != op.Result {
		return op.unavailable("validate", http.StatusOK, "unexpected_result")
	}
	return nil
}
