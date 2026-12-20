package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"banana-async-gateway/internal/config"
	"banana-async-gateway/internal/domain"
	"banana-async-gateway/internal/parenttask"
	"banana-async-gateway/internal/security"
)

type ForwardOutcome struct {
	Summary            *domain.ResultSummary
	ErrorCode          string
	ErrorMessage       string
	TransportUncertain bool
}

type Forwarder struct {
	authority      *parenttask.Client
	baseURL        string
	client         *http.Client
	encryptionKey  []byte
	requestTimeout time.Duration
}

func NewForwarder(cfg config.Config) (*Forwarder, error) {
	encryptionKey, err := security.ParseEncryptionKey(cfg.TaskPayloadEncryptionKey)
	if err != nil {
		return nil, err
	}

	return &Forwarder{
		authority:      parenttask.New(cfg),
		baseURL:        strings.TrimRight(cfg.NewAPIBaseURL, "/"),
		client:         &http.Client{Timeout: cfg.NewAPIRequestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		encryptionKey:  encryptionKey,
		requestTimeout: cfg.NewAPIRequestTimeout,
	}, nil
}

func (f *Forwarder) Forward(ctx context.Context, task *domain.Task, payload *domain.TaskPayload, onDispatched func(context.Context) error) (ForwardOutcome, error) {
	if task == nil || payload == nil {
		return ForwardOutcome{}, fmt.Errorf("task and payload are required")
	}

	authHeader, err := security.DecryptAuthorization(payload.AuthorizationCrypt, f.encryptionKey)
	if err != nil {
		return ForwardOutcome{
			ErrorCode:    "unknown_error",
			ErrorMessage: fmt.Sprintf("decrypt authorization: %v", err),
		}, nil
	}

	requestURL, err := buildForwardURL(f.baseURL, task.RequestPath, task.RequestQuery)
	if err != nil {
		return ForwardOutcome{
			ErrorCode:    "unknown_error",
			ErrorMessage: fmt.Sprintf("build upstream request: %v", err),
		}, nil
	}

	outcome, retry, callErr := f.doForward(ctx, requestURL, authHeader, task, payload, onDispatched)
	if callErr != nil {
		return ForwardOutcome{}, callErr
	}
	if retry {
		return ForwardOutcome{
			ErrorCode:    "upstream_timeout",
			ErrorMessage: "upstream request timed out",
		}, nil
	}
	return outcome, nil
}

func (f *Forwarder) doForward(ctx context.Context, requestURL, authHeader string, task *domain.Task, payload *domain.TaskPayload, onDispatched func(context.Context) error) (ForwardOutcome, bool, error) {
	requestCtx := ctx
	var cancel context.CancelFunc
	if f.requestTimeout > 0 {
		requestCtx, cancel = context.WithTimeout(ctx, f.requestTimeout)
		defer cancel()
	}

	body := payload.RequestBodyJSON
	managed := parenttask.IsManaged(task)
	if managed {
		if authHeader != parenttask.GrantAuthorization || f.authority == nil || !payload.ExpiresAt.After(time.Now()) {
			return ForwardOutcome{ErrorCode: "grant_denied", ErrorMessage: "task authorization unavailable or expired"}, false, nil
		}
		normalized, err := parenttask.CanonicalBody(body)
		if err != nil {
			return ForwardOutcome{ErrorCode: "invalid_request", ErrorMessage: "invalid stored task"}, false, nil
		}
		body = normalized
	}
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		return ForwardOutcome{
			ErrorCode:    "unknown_error",
			ErrorMessage: fmt.Sprintf("create upstream request: %v", err),
		}, false, nil
	}
	copyForwardHeaders(req.Header, payload.ForwardHeaders)
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("X-Banana-Task-ID", task.ID)
	req.Header.Set("X-Banana-Async-Source", "local-gateway")
	req.Header.Del("Content-Encoding")
	if managed {
		if err := f.authority.SignDispatch(req, task.ID, body); err != nil {
			return ForwardOutcome{}, false, err
		}
	}

	// 持久化派发意图之后才允许出站。即使此时退出，恢复也不会重复付费。
	if onDispatched == nil {
		return ForwardOutcome{}, false, errors.New("dispatch recorder required")
	}
	if err := onDispatched(requestCtx); err != nil {
		return ForwardOutcome{}, false, fmt.Errorf("record dispatch: %w", err)
	}
	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			wroteRequest.Store(true)
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))

	resp, err := f.httpClient().Do(req)
	if err != nil {
		if wroteRequest.Load() {
			return ForwardOutcome{
				ErrorCode:          "upstream_transport_uncertain",
				ErrorMessage:       "connection to newapi broke after request dispatch; task result may be uncertain",
				TransportUncertain: true,
			}, false, nil
		}
		if managed {
			if cancelErr := f.authority.Cancel(ctx, task.ID); cancelErr != nil {
				return ForwardOutcome{ErrorCode: "upstream_transport_uncertain", ErrorMessage: "pre-dispatch failure could not be verified", TransportUncertain: true}, false, nil
			}
			return ForwardOutcome{ErrorCode: "upstream_error", ErrorMessage: "could not connect to newapi before request dispatch"}, false, nil
		}
		if isTimeoutError(err) {
			return ForwardOutcome{}, true, nil
		}
		return ForwardOutcome{
			ErrorCode:    "upstream_error",
			ErrorMessage: err.Error(),
		}, false, nil
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		if managed || wroteRequest.Load() {
			return ForwardOutcome{
				ErrorCode:          "upstream_transport_uncertain",
				ErrorMessage:       "connection to newapi broke after request dispatch; task result may be uncertain",
				TransportUncertain: true,
			}, false, nil
		}
		return ForwardOutcome{
			ErrorCode:    "upstream_error",
			ErrorMessage: err.Error(),
		}, false, nil
	}

	if managed && resp.Header.Get("X-Banana-Result") == "rejected" && (resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusConflict) {
		// 仅当主库确认原授权未被消费，才能把这次拒绝归为派发前失败。
		if err := f.authority.Cancel(ctx, task.ID); err != nil {
			return ForwardOutcome{ErrorCode: "upstream_transport_uncertain", ErrorMessage: "task rejection could not be verified", TransportUncertain: true}, false, nil
		}
		if resp.StatusCode == http.StatusPaymentRequired {
			return ForwardOutcome{ErrorCode: "insufficient_balance", ErrorMessage: "insufficient balance before dispatch"}, false, nil
		}
		return ForwardOutcome{ErrorCode: "grant_denied", ErrorMessage: "task authorization or pricing changed before dispatch"}, false, nil
	}
	if managed && (resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout || resp.Header.Get("X-Banana-Result") == "uncertain") {
		return ForwardOutcome{ErrorCode: "upstream_transport_uncertain", ErrorMessage: "task acceptance is uncertain; check the original task", TransportUncertain: true}, false, nil
	}
	if managed && resp.StatusCode == http.StatusPaymentRequired {
		return ForwardOutcome{ErrorCode: "upstream_error", ErrorMessage: "provider rejected the request"}, false, nil
	}
	if resp.StatusCode == http.StatusRequestTimeout {
		return ForwardOutcome{}, true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return classifyHTTPFailure(resp.StatusCode, bodyBytes), false, nil
	}

	summary, summaryErr := ExtractResultSummary(task.RequestProtocol, bodyBytes)
	if summaryErr != nil {
		// 已解析的无图结果是明确失败，受管任务的未知响应仍需核对原单。
		if !summaryErr.knownNoImage && (managed || (wroteRequest.Load() && strings.Contains(summaryErr.Message, "unexpected end of JSON input"))) {
			return ForwardOutcome{
				ErrorCode:          "upstream_transport_uncertain",
				ErrorMessage:       "connection to newapi broke after request dispatch; task result may be uncertain",
				TransportUncertain: true,
			}, false, nil
		}
		return ForwardOutcome{
			ErrorCode:    summaryErr.Code,
			ErrorMessage: summaryErr.Message,
		}, false, nil
	}

	return ForwardOutcome{Summary: summary}, false, nil
}

func buildForwardURL(baseURL, requestPath, rawQuery string) (string, error) {
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}

	resolved := parsedBase.ResolveReference(&url.URL{
		Path:     requestPath,
		RawQuery: rawQuery,
	})
	return resolved.String(), nil
}

func copyForwardHeaders(header http.Header, source map[string]string) {
	for key, value := range source {
		if value == "" {
			continue
		}
		switch http.CanonicalHeaderKey(key) {
		case "Authorization", "Content-Encoding", "Content-Length", "Host":
			continue
		default:
			header.Set(key, value)
		}
	}
}

func classifyHTTPFailure(statusCode int, body []byte) ForwardOutcome {
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = fmt.Sprintf("upstream returned status %d", statusCode)
	}

	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ForwardOutcome{ErrorCode: "auth_failed", ErrorMessage: message}
	case http.StatusPaymentRequired:
		return ForwardOutcome{ErrorCode: "insufficient_balance", ErrorMessage: message}
	case http.StatusTooManyRequests:
		return ForwardOutcome{ErrorCode: "upstream_rate_limited", ErrorMessage: message}
	case http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity:
		return ForwardOutcome{ErrorCode: "invalid_request", ErrorMessage: message}
	default:
		if statusCode >= http.StatusInternalServerError {
			return ForwardOutcome{ErrorCode: "upstream_error", ErrorMessage: message}
		}
		return ForwardOutcome{ErrorCode: "upstream_error", ErrorMessage: message}
	}
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (f *Forwarder) httpClient() *http.Client {
	if f.client != nil {
		return f.client
	}
	return http.DefaultClient
}
